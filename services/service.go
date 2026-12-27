package services

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"time"

	creds "github.com/Rocket-Rescue-Node/credentials"
	"github.com/Rocket-Rescue-Node/credentials/pb"
	"github.com/Rocket-Rescue-Node/rescue-api/external"
	"github.com/Rocket-Rescue-Node/rescue-api/models"
	authz "github.com/Rocket-Rescue-Node/rescue-api/models/authorization"
	"github.com/Rocket-Rescue-Node/rescue-api/util"
	"github.com/Rocket-Rescue-Node/rescue-proxy/metrics"
	"github.com/ethereum/go-ethereum/accounts"
	"github.com/ethereum/go-ethereum/common"
	"go.uber.org/zap"
)

const (
	// NodeRegistryMaxAge is the maximum age of a registry before it is considered stale.
	NodeRegistryMaxAge = 1 * time.Hour

	// Maximum accepted signature size in bytes (fits within the 2 KiB HTTP body limit).
	maxSignatureSize = 900

	// Maximum concurrent remote EIP-1271 validations.
	maxConcurrentEIP1271 = 16

	// Timeout covering EIP-1271 queue wait and RPC execution.
	eip1271Timeout = 5 * time.Second
)

type eip1271Validator interface {
	ValidateEIP1271(ctx context.Context, dataHash *common.Hash, signature *[]byte, address *common.Address) (bool, error)
	Close() error
}

type ValidationError struct {
	msg string
}

func (v *ValidationError) Error() string {
	return v.msg
}

func (v *ValidationError) Is(err error) bool {
	_, ok := err.(*ValidationError)
	return ok
}

type AuthenticationError struct {
	msg string
}

func (a *AuthenticationError) Error() string {
	return a.msg
}

func (a *AuthenticationError) Is(err error) bool {
	_, ok := err.(*AuthenticationError)
	return ok
}

type AuthorizationError struct {
	msg string
}

func (a *AuthorizationError) Error() string {
	return a.msg
}

func (a *AuthorizationError) Is(err error) bool {
	_, ok := err.(*AuthorizationError)
	return ok
}

// ServiceConfig contains the configuration for a Service.
type ServiceConfig struct {
	DB                   *sql.DB
	CM                   *creds.CredentialManager
	Nodes                *models.NodeRegistry
	WithdrawalAddresses  *models.NodeRegistry
	Logger               *zap.Logger
	EnableSoloValidators bool

	RescueProxyAddr       string
	RescueProxySecureGRPC bool
}

// Services contain business logic, are responsible for interacting with the database,
// and with external services.
// They are called by the API handlers.
type Service struct {
	// Credentials
	cm                *creds.CredentialManager
	credRequestRegexp *regexp.Regexp

	// Active nodes on the Rocket Pool network
	nodes *models.NodeRegistry

	// Active validators' withdrawal addresses
	withdrawalAddresses *models.NodeRegistry

	// Database
	db                         *sql.DB
	getCredEventsStmt          *sql.Stmt
	getCredEventTimestampsStmt *sql.Stmt
	addCredEventStmt           *sql.Stmt
	isNodeAuthorizedStmt       *sql.Stmt

	m      *metrics.MetricsRegistry
	logger *zap.Logger

	enableSoloValidators bool

	rescueProxyClient eip1271Validator
	eip1271Sem        chan struct{}
}

func NewService(config *ServiceConfig) *Service {
	re := regexp.MustCompile(credentialRequestPattern)
	return &Service{
		cm:                   config.CM,
		db:                   config.DB,
		nodes:                config.Nodes,
		withdrawalAddresses:  config.WithdrawalAddresses,
		credRequestRegexp:    re,
		logger:               config.Logger,
		enableSoloValidators: config.EnableSoloValidators,
		rescueProxyClient: external.NewRescueProxyAPIClient(
			config.Logger,
			config.RescueProxyAddr,
			config.RescueProxySecureGRPC,
		),
		eip1271Sem: make(chan struct{}, maxConcurrentEIP1271),
	}
}

func (s *Service) Init() error {
	s.m = metrics.NewMetricsRegistry("service")
	if err := s.createTables(); err != nil {
		return err
	}
	if err := s.prepareStatements(); err != nil {
		return err
	}
	s.registerLifetimeMetrics()
	return nil
}

// LifetimeStats contains lifetime usage totals for the rescue node.
type LifetimeStats struct {
	AccessGrantedRocketpool int64
	AccessGrantedSolo       int64
	UsersRocketpool         int64
	UsersSolo               int64
	Periods                 PeriodStats
}

// PeriodUsage contains usage totals (all operator types) over a rolling window.
type PeriodUsage struct {
	AccessGranted int64
	Users         int64
}

// PeriodStats contains usage over rolling week/month/year windows.
type PeriodStats struct {
	Week  PeriodUsage
	Month PeriodUsage
	Year  PeriodUsage
}

func (s *Service) registerLifetimeMetrics() {
	// Lifetime times access was granted, by operator type.
	// Sum these in Grafana for a total; no separate total metric is needed.
	s.m.GaugeFunc("lifetime_access_granted_rocketpool", func() float64 {
		n, err := s.countCredentialEvents(pb.OperatorType_OT_ROCKETPOOL)
		if err != nil {
			s.logger.Error("Failed to query lifetime access granted count",
				zap.Int("operator_type", int(pb.OperatorType_OT_ROCKETPOOL)),
				zap.Error(err),
			)
			return 0
		}
		return float64(n)
	})
	s.m.GaugeFunc("lifetime_access_granted_solo", func() float64 {
		n, err := s.countCredentialEvents(pb.OperatorType_OT_SOLO)
		if err != nil {
			s.logger.Error("Failed to query lifetime access granted count",
				zap.Int("operator_type", int(pb.OperatorType_OT_SOLO)),
				zap.Error(err),
			)
			return 0
		}
		return float64(n)
	})

	// Lifetime distinct users (node IDs), by operator type.
	s.m.GaugeFunc("lifetime_users_rocketpool", func() float64 {
		n, err := s.countDistinctCredentialUsers(pb.OperatorType_OT_ROCKETPOOL)
		if err != nil {
			s.logger.Error("Failed to query lifetime users count",
				zap.Int("operator_type", int(pb.OperatorType_OT_ROCKETPOOL)),
				zap.Error(err),
			)
			return 0
		}
		return float64(n)
	})
	s.m.GaugeFunc("lifetime_users_solo", func() float64 {
		n, err := s.countDistinctCredentialUsers(pb.OperatorType_OT_SOLO)
		if err != nil {
			s.logger.Error("Failed to query lifetime users count",
				zap.Int("operator_type", int(pb.OperatorType_OT_SOLO)),
				zap.Error(err),
			)
			return 0
		}
		return float64(n)
	})
}

// GetLifetimeStats returns lifetime access-granted and distinct-user counts by operator type.
func (s *Service) GetLifetimeStats() (*LifetimeStats, error) {
	accessRP, err := s.countCredentialEvents(pb.OperatorType_OT_ROCKETPOOL)
	if err != nil {
		return nil, err
	}
	accessSolo, err := s.countCredentialEvents(pb.OperatorType_OT_SOLO)
	if err != nil {
		return nil, err
	}
	usersRP, err := s.countDistinctCredentialUsers(pb.OperatorType_OT_ROCKETPOOL)
	if err != nil {
		return nil, err
	}
	usersSolo, err := s.countDistinctCredentialUsers(pb.OperatorType_OT_SOLO)
	if err != nil {
		return nil, err
	}
	periods, err := s.getPeriodStats()
	if err != nil {
		return nil, err
	}
	return &LifetimeStats{
		Periods:                 *periods,
		AccessGrantedRocketpool: accessRP,
		AccessGrantedSolo:       accessSolo,
		UsersRocketpool:         usersRP,
		UsersSolo:               usersSolo,
	}, nil
}

func (s *Service) countCredentialEvents(ot pb.OperatorType) (int64, error) {
	var count int64
	err := s.db.QueryRow(
		`SELECT COUNT(*) FROM credential_events WHERE operator_type = ? AND type = ?;`,
		ot, models.CredentialIssued,
	).Scan(&count)
	return count, err
}

// getPeriodStats returns access-granted and distinct-user counts over the
// last 7, 30 and 365 days.
func (s *Service) getPeriodStats() (*PeriodStats, error) {
	now := time.Now()
	week := now.AddDate(0, 0, -7).Unix()
	month := now.AddDate(0, 0, -30).Unix()
	year := now.AddDate(0, 0, -365).Unix()

	var p PeriodStats
	err := s.db.QueryRow(`
		SELECT
			COUNT(CASE WHEN timestamp >= ?1 THEN 1 END),
			COUNT(DISTINCT CASE WHEN timestamp >= ?1 THEN node_id END),
			COUNT(CASE WHEN timestamp >= ?2 THEN 1 END),
			COUNT(DISTINCT CASE WHEN timestamp >= ?2 THEN node_id END),
			COUNT(*),
			COUNT(DISTINCT node_id)
		FROM credential_events WHERE timestamp >= ?3 AND timestamp <= ?4 AND type = ?5;`,
		week, month, year, now.Unix(), models.CredentialIssued,
	).Scan(
		&p.Week.AccessGranted, &p.Week.Users,
		&p.Month.AccessGranted, &p.Month.Users,
		&p.Year.AccessGranted, &p.Year.Users,
	)
	if err != nil {
		return nil, err
	}
	return &p, nil
}

func (s *Service) countDistinctCredentialUsers(ot pb.OperatorType) (int64, error) {
	var count int64
	err := s.db.QueryRow(
		`SELECT COUNT(DISTINCT node_id) FROM credential_events WHERE operator_type = ? AND type = ?;`,
		ot, models.CredentialIssued,
	).Scan(&count)
	return count, err
}

func (s *Service) migrateTables() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer rollback(tx)

	// If operator_type isn't on the table, create it.
	var c int
	err = tx.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('credential_events') WHERE name = 'operator_type';`).Scan(&c)
	if err != nil {
		return err
	}

	if c == 0 {
		// Update the primary key by copying the table, dropping the old version, and renaming it.
		// Insert 0s for operator_type, as all events prior to the migration were RP NOs, who have operator_type 0.
		stmts := []string{
			`CREATE TABLE _credential_events_copy (
				node_id BLOB(20) NOT NULL,
				timestamp INTEGER NOT NULL,
				type INTEGER CHECK (type >= 0 AND type <= 1) NOT NULL,
				operator_type INTEGER NOT NULL,
				PRIMARY KEY (node_id, operator_type, timestamp)
			);`,
			`INSERT INTO _credential_events_copy (node_id, timestamp, type, operator_type)
				SELECT node_id, timestamp, type, 0 FROM credential_events;`,
			`DROP TABLE credential_events;`,
			`ALTER TABLE _credential_events_copy RENAME TO credential_events;`,
		}
		for _, stmt := range stmts {
			if _, err := tx.Exec(stmt); err != nil {
				return err
			}
		}
	}

	return tx.Commit()
}

func (s *Service) createTables() error {
	_, err := s.db.Exec(`
		CREATE TABLE IF NOT EXISTS credential_events (
			node_id BLOB(20) NOT NULL,
			timestamp INTEGER NOT NULL,
			type INTEGER CHECK (type >= 0 AND type <= 1) NOT NULL,
			PRIMARY KEY (node_id, timestamp)
		);
		CREATE TABLE IF NOT EXISTS authorization_rules (
			node_id BLOB(20) NOT NULL,
			resource INTEGER CHECK (resource >= 0 AND resource <=1) NOT NULL,
			action INTEGER CHECK (action >= 0 AND action <= 1) NOT NULL,
			PRIMARY KEY (node_id, resource)
		);
	`)
	if err != nil {
		return err
	}

	err = s.migrateTables()
	if err != nil {
		return err
	}
	return nil
}

func (s *Service) prepareStatements() error {
	var err error

	if s.getCredEventsStmt, err = s.db.Prepare(`
		SELECT
			COALESCE(MAX(CASE WHEN timestamp <= ?3 THEN timestamp END), 0),
			COUNT(*),
			COUNT(CASE WHEN timestamp > ?3 THEN 1 END)
		FROM credential_events
		WHERE node_id = ?1 AND timestamp > ?2 AND type = ?4 AND operator_type = ?5;
	`); err != nil {
		return err
	}

	if s.getCredEventTimestampsStmt, err = s.db.Prepare(`
		SELECT timestamp FROM credential_events WHERE node_id = ? AND timestamp > ? AND timestamp <= ? AND type = ? AND operator_type = ? ORDER BY timestamp DESC;
	`); err != nil {
		return err
	}

	if s.addCredEventStmt, err = s.db.Prepare(`
		INSERT INTO credential_events (node_id, timestamp, type, operator_type) VALUES (?, ?, ?, ?);
	`); err != nil {
		return err
	}

	if s.isNodeAuthorizedStmt, err = s.db.Prepare(`
		SELECT EXISTS(
			SELECT 1 FROM authorization_rules
			WHERE node_id = ? AND resource = ? AND action = ?
		);
	`); err != nil {
		return err
	}

	return nil
}

// isNodeRegistered checks if a Node is registered on the Rocket Pool network.
func (s *Service) isNodeRegistered(nodeID *models.NodeID) bool {
	present, err := s.nodes.Has(*nodeID)
	if errors.Is(err, models.ErrRegistryStale) {
		s.logger.Error("Node registry is too old, refusing access to node",
			zap.String("nodeID", nodeID.Hex()))
		s.m.Counter("old_node_registry").Inc()
		return false
	}
	return present
}

// isWithdrawalAddress checks if an address is the withdrawal credential for at least one active validator.
func (s *Service) isWithdrawalAddress(nodeID *models.NodeID) bool {
	present, err := s.withdrawalAddresses.Has(*nodeID)
	if errors.Is(err, models.ErrRegistryStale) {
		s.logger.Error("Withdrawal Address registry is too old, refusing access to user",
			zap.String("withdrawal_address", nodeID.Hex()))
		s.m.Counter("old_withdrawal_address_registry").Inc()
		return false
	}
	return present
}

// isNodeAuthorized checks if a Node is authorized to access a Resource.
// If tx is non-nil, the query runs inside that transaction.
func (s *Service) isNodeAuthorized(ctx context.Context, tx *sql.Tx, nodeID *models.NodeID, svc authz.Resource) (bool, error) {
	var row *sql.Row
	if tx != nil {
		stmt := tx.StmtContext(ctx, s.isNodeAuthorizedStmt)
		defer stmt.Close()
		row = stmt.QueryRowContext(ctx, nodeID.Bytes(), svc, authz.Deny)
	} else {
		row = s.isNodeAuthorizedStmt.QueryRowContext(ctx, nodeID.Bytes(), svc, authz.Deny)
	}
	var denied bool
	if err := row.Scan(&denied); err != nil {
		s.logger.Error("Failed to query database", zap.Error(err))
		return false, err
	}
	return !denied, nil
}

func (s *Service) checkRequestAge(msg *[]byte) error {
	// Check if the request is fresh
	tsSecs, err := s.getTimestampFromRequest(string(*msg))
	if err != nil {
		s.m.Counter("invalid_timestamp").Inc()
		return &ValidationError{"invalid timestamp"}
	}
	ts := time.Unix(tsSecs, 0)
	if time.Since(ts) > credsRequestMaxAge {
		s.m.Counter("timestamp_too_old").Inc()
		return &AuthenticationError{"timestamp is too old"}
	}

	if time.Until(ts) > credsRequestMaxAge {
		s.m.Counter("timestamp_too_old").Inc() // Too lazy to update metric name, please don't change it
		return &AuthenticationError{"timestamp is from too far in the future"}
	}

	return nil
}

func (s *Service) checkNodeAuthorization(ctx context.Context, tx *sql.Tx, nodeID *models.NodeID, ot creds.OperatorType) error {
	// Check if this node is part of Rocket Pool, or a valid withdrawal address
	switch ot {
	case pb.OperatorType_OT_ROCKETPOOL:
		if !s.isNodeRegistered(nodeID) {
			s.m.Counter("node_not_registered").Inc()
			return &AuthorizationError{"node is not registered"}
		}
	case pb.OperatorType_OT_SOLO:
		if !s.enableSoloValidators {
			s.m.Counter("solo_traffic_shedding").Inc()
			return &AuthorizationError{"solo validators are currently not permitted"}
		}
		if !s.isWithdrawalAddress(nodeID) {
			s.m.Counter("solo_not_withdrawal_address").Inc()
			return &AuthorizationError{"wallet is not a withdrawal address for any validator"}
		}
	default:
		return &ValidationError{"unsupported operator type"}
	}

	// Make sure that the node is not banned from using the service.
	authorized, err := s.isNodeAuthorized(ctx, tx, nodeID, authz.CredentialService)
	if err != nil {
		return err
	}
	if !authorized {
		s.m.Counter("user_banned").Inc()
		return &AuthorizationError{"node is not authorized"}
	}

	return nil
}

func (s *Service) validateEIP1271(ctx context.Context, msg []byte, sig []byte, expectedNodeId common.Address) error {
	ctx, cancel := context.WithTimeout(ctx, eip1271Timeout)
	defer cancel()

	select {
	case s.eip1271Sem <- struct{}{}:
		defer func() { <-s.eip1271Sem }()
	case <-ctx.Done():
		return ctx.Err()
	}

	dataHash := common.BytesToHash(accounts.TextHash(msg))
	valid, err := s.rescueProxyClient.ValidateEIP1271(ctx, &dataHash, &sig, &expectedNodeId)
	if err != nil {
		s.logger.Error("EIP-1271 signature validation RPC failed",
			zap.String("address", expectedNodeId.Hex()),
			zap.Error(err),
		)
		return err
	}
	if !valid {
		s.m.Counter("failed_auth").Inc()
		return &AuthenticationError{"invalid signature: both EOA and EIP-1271 validation failed"}
	}
	return nil
}

func (s *Service) validateSignedRequest(ctx context.Context, msg []byte, sig []byte, expectedNodeId common.Address, ot pb.OperatorType) (common.Address, error) {
	// Check request age
	if err := s.checkRequestAge(&msg); err != nil {
		return common.Address{}, err
	}

	if len(sig) == 0 || len(sig) > maxSignatureSize {
		s.m.Counter("failed_auth").Inc()
		return common.Address{}, &AuthenticationError{"invalid signature"}
	}

	// Try EOA recovery first; fall back to EIP-1271 for contract signatures or address mismatches.
	recoveredNodeId, err := util.RecoverAddressFromSignature(msg, sig)
	if err != nil {
		s.logger.Debug("ECDSA signature recovery failed; falling back to EIP-1271",
			zap.String("address", expectedNodeId.Hex()),
			zap.Error(err),
		)
	} else {
		s.logger.Info("Recovered nodeID from signature", zap.String("nodeID", recoveredNodeId.Hex()))
	}

	if err != nil || *recoveredNodeId != expectedNodeId {
		if err := s.validateEIP1271(ctx, msg, sig, expectedNodeId); err != nil {
			return common.Address{}, err
		}
	}

	// Check authorization
	if err := s.checkNodeAuthorization(ctx, nil, &expectedNodeId, ot); err != nil {
		return common.Address{}, err
	}

	return expectedNodeId, nil
}

func (s *Service) Deinit() {
	// Close prepared statements
	for _, stmt := range []**sql.Stmt{
		&s.getCredEventsStmt,
		&s.getCredEventTimestampsStmt,
		&s.addCredEventStmt,
		&s.isNodeAuthorizedStmt,
	} {
		if *stmt == nil {
			continue
		}
		(*stmt).Close()
		*stmt = nil
	}

	if s.rescueProxyClient != nil {
		if err := s.rescueProxyClient.Close(); err != nil && s.logger != nil {
			s.logger.Error("Error closing rescue-proxy gRPC client", zap.Error(err))
		}
	}

	if s.m != nil {
		s.m.UnregisterAll()
	}
}

func rollback(tx *sql.Tx) {
	_ = tx.Rollback()
}
