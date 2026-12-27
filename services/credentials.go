package services

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/Rocket-Rescue-Node/credentials"
	"github.com/Rocket-Rescue-Node/credentials/pb"
	"github.com/Rocket-Rescue-Node/rescue-api/models"
	"github.com/ethereum/go-ethereum/common"

	"github.com/mattn/go-sqlite3"

	"go.uber.org/zap"
)

const (
	// A credential will be reused if it is valid for at least this long.
	credsMinValidityWindow = time.Duration(48) * time.Hour

	// The pattern for credential request messages.
	credentialRequestPattern = `(?i)^Rescue Node ([0-9]{10})$`
	// The maximum age for a credential request to be considered valid.
	credsRequestMaxAge = time.Duration(15) * time.Minute
)

type quota struct {
	// Max number of credentials that can be requested in a given time window.
	count uint
	// Time window in which the credential quota is calculated.
	window time.Duration
	// Duration a credential is valid for
	authValidityWindow time.Duration
}

var (
	// The delay between retries when creating a credential.
	// Values are taken from SQLite's default busy handler.
	dbTryDelayMs = []int{1, 2, 5, 10, 15, 20, 25, 25, 25, 50, 50, 100}

	quotas = map[credentials.OperatorType]quota{
		pb.OperatorType_OT_ROCKETPOOL: {
			count:              4,
			window:             time.Duration(365*24) * time.Hour,
			authValidityWindow: time.Duration(15*24) * time.Hour,
		},
		pb.OperatorType_OT_SOLO: {
			count:              3,
			window:             time.Duration(365*24) * time.Hour,
			authValidityWindow: time.Duration(10*24) * time.Hour,
		},
	}
)

func credsQuotaWindow(ot credentials.OperatorType) time.Duration {
	quota, ok := quotas[ot]
	if !ok {
		// Default to a year
		return time.Duration(365*24) * time.Hour
	}

	return quota.window
}

func credsQuota(ot credentials.OperatorType) int64 {
	quota, ok := quotas[ot]
	if !ok {
		// Default to one
		return 1
	}

	return int64(quota.count)
}

func AuthValidityWindow(ot credentials.OperatorType) time.Duration {
	quota, ok := quotas[ot]
	if !ok {
		// Default to 10 days
		return time.Duration(10*24) * time.Hour
	}

	return quota.authValidityWindow
}

func GetQuotaJSON(ot credentials.OperatorType) (json.RawMessage, error) {
	quotaData := map[string]interface{}{
		"count":              uint(credsQuota(ot)),
		"window":             int64(credsQuotaWindow(ot).Seconds()),
		"authValidityWindow": int64(AuthValidityWindow(ot).Seconds()),
	}

	quotaJson, err := json.Marshal(quotaData)
	if err != nil {
		return nil, err
	}

	return quotaJson, nil
}

// Creates a new credential for a node. If a valid credential already exists, it will be returned instead.
// This method validates the request once and retries recoverable SQLite errors.
func (s *Service) CreateCredentialWithRetry(ctx context.Context, msg []byte, sig []byte, expectedNodeId common.Address, ot credentials.OperatorType) (*models.AuthenticatedCredential, error) {
	s.m.Counter("create_credential_with_retry").Inc()

	nodeID, err := s.validateSignedRequest(ctx, msg, sig, expectedNodeId, ot)
	if err != nil {
		s.m.Counter("create_credential_unrecoverable_error").Inc()
		return nil, err
	}

	var cred *models.AuthenticatedCredential
	var try int
	for try = range dbTryDelayMs {
		if cred, err = s.createCredentialForNode(ctx, nodeID, ot); err == nil {
			break
		}

		sqliteErr, ok := errors.AsType[sqlite3.Error](err)
		if !ok {
			s.m.Counter("create_credential_unrecoverable_error").Inc()
			break
		}
		if sqliteErr.Code != sqlite3.ErrLocked &&
			sqliteErr.Code != sqlite3.ErrBusy &&
			sqliteErr.Code != sqlite3.ErrConstraint {
			break
		}
		if try == len(dbTryDelayMs)-1 {
			break
		}

		sleepFor := dbTryDelayMs[try]
		s.logger.Warn("Failed to issue credential. Retrying",
			zap.Int("try", try+1),
			zap.Int("retryMs", sleepFor),
			zap.Error(err),
		)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Duration(sleepFor) * time.Millisecond):
		}
	}

	if err != nil {
		s.logger.Warn("Failed to issue credential. Giving up.",
			zap.Int("tries", try+1),
			zap.Error(err))
	}

	return cred, err
}

// Creates a new credential for a node. If a valid credential exists, it will be returned instead.
// No retry logic is implemented, so it is up to the caller to retry if it does not succeed.
func (s *Service) CreateCredential(ctx context.Context, msg []byte, sig []byte, expectedNodeId common.Address, ot credentials.OperatorType) (*models.AuthenticatedCredential, error) {
	nodeID, err := s.validateSignedRequest(ctx, msg, sig, expectedNodeId, ot)
	if err != nil {
		return nil, err
	}
	return s.createCredentialForNode(ctx, nodeID, ot)
}

func (s *Service) createCredentialForNode(ctx context.Context, nodeID common.Address, ot credentials.OperatorType) (*models.AuthenticatedCredential, error) {
	// Start a transaction to ensure that parallel requests do not create duplicate credentials.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer rollback(tx)

	// Re-check registry eligibility and bans inside the transaction across retries.
	if err := s.checkNodeAuthorization(ctx, tx, &nodeID, ot); err != nil {
		return nil, err
	}

	// Fetch the last credential and the number of credentials issued for this node in the current
	// window. This is done to ensure that:
	// - If a valid credential still exists, reissue it instead of creating a new one.
	// - The node does not request more credentials than allowed.
	now := time.Now()
	// The timestamp of the first event in the current window.
	currentWindowStart := now.Add(-credsQuotaWindow(ot)).Unix()
	gcs := tx.StmtContext(ctx, s.getCredEventsStmt)
	defer gcs.Close()
	row := gcs.QueryRowContext(ctx, nodeID.Bytes(), currentWindowStart, now.Unix(), models.CredentialIssued, ot)
	var lastCredTimestamp, credsCount, futureCount int64
	if err = row.Scan(&lastCredTimestamp, &credsCount, &futureCount); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if futureCount > 0 {
		s.logger.Error("Future credential event detected; refusing issuance",
			zap.String("nodeID", nodeID.Hex()),
			zap.Int64("futureCount", futureCount),
			zap.String("operatorType", ot.String()),
		)
		return nil, errors.New("future credential event detected")
	}

	// Reissue the last credential if it's still valid, and
	//  * It expires in more than credsMinValidityWindow seconds, or
	//  * No more credentials can be issued in the current window.
	created := time.Unix(lastCredTimestamp, 0)
	expires := created.Add(AuthValidityWindow(ot))
	if expires.After(now) && (expires.Sub(now) > credsMinValidityWindow || credsCount >= credsQuota(ot)) {
		s.m.Counter("create_credential_recycled").Inc()
		return s.cm.Create(created, nodeID.Bytes(), ot)
	}

	// Has the node reached its quota for the current window?
	if credsCount >= credsQuota(ot) {
		s.logger.Warn("Node has reached its quota for the current window",
			zap.String("nodeID", nodeID.Hex()),
			zap.Int64("credsCount", credsCount),
			zap.Int64("credsQuota", credsQuota(ot)),
			zap.Int64("currentWindowStart", currentWindowStart),
			zap.String("operatorType", ot.String()),
		)
		s.m.Counter("create_credential_quota_exceeded").Inc()
		return nil, &AuthorizationError{"node has requested too many credentials"}
	}

	// Store a "credential issued" event in the database.
	acs := tx.StmtContext(ctx, s.addCredEventStmt)
	defer acs.Close()
	_, err = acs.ExecContext(ctx, nodeID.Bytes(), now.Unix(), models.CredentialIssued, ot)
	if err != nil {
		return nil, err
	}

	// Create the credential.
	cred, err := s.cm.Create(now, nodeID.Bytes(), ot)
	if err != nil {
		return nil, err
	}

	// Commit the transaction.
	if err := tx.Commit(); err != nil {
		return nil, err
	}

	s.logger.Info(
		"Issued credential",
		zap.String("nodeID", hex.EncodeToString(cred.Credential.NodeId)),
		zap.String("operatorType", ot.String()),
		zap.Int64("timestamp", cred.Credential.Timestamp),
	)

	s.m.Counter("create_credential_created").Inc()
	return cred, nil
}

func (s *Service) getTimestampFromRequest(msg string) (int64, error) {
	matches := s.credRequestRegexp.FindStringSubmatch(msg)
	if len(matches) != 2 {
		return -1, &ValidationError{"invalid request format"}
	}
	return strconv.ParseInt(matches[1], 10, 64)
}
