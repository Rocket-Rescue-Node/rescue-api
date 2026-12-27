package services

import (
	"context"
	"time"

	"github.com/Rocket-Rescue-Node/credentials"
	"github.com/Rocket-Rescue-Node/rescue-api/models"
	"github.com/ethereum/go-ethereum/common"
	"go.uber.org/zap"
)

type OperatorInfo struct {
	CredentialEvents []int64 `json:"credentialEvents"`
}

func (s *Service) GetOperatorInfo(ctx context.Context, msg []byte, sig []byte, expectedNodeId common.Address, ot credentials.OperatorType) (*OperatorInfo, error) {
	var err error

	// Validate request
	nodeID, err := s.validateSignedRequest(ctx, msg, sig, expectedNodeId, ot)
	if err != nil {
		return nil, err
	}

	// Query credentials issued for this nodeID in the current window.
	now := time.Now()
	currentWindowStart := now.Add(-credsQuotaWindow(ot)).Unix()

	rows, err := s.getCredEventTimestampsStmt.QueryContext(ctx, nodeID.Bytes(), currentWindowStart, now.Unix(), models.CredentialIssued, ot)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	// Parse credential events
	var events = []int64{}
	var credCount int64 = 0
	for rows.Next() {
		row_timestamp := int64(0)
		if err := rows.Scan(&row_timestamp); err != nil {
			s.logger.Error("Error scanning credential event row", zap.Error(err))
			return nil, err
		}
		events = append(events, row_timestamp)
		credCount += 1
		if credCount == credsQuota(ot) {
			break
		}
	}
	if err := rows.Err(); err != nil {
		s.logger.Error("Error iterating credential event rows", zap.Error(err))
		return nil, err
	}

	s.logger.Info(
		"Retrieved operator info",
		zap.String("nodeID", nodeID.String()),
		zap.String("operatorType", ot.String()),
	)
	s.m.Counter("retrieved_operator_info").Inc()

	return &OperatorInfo{CredentialEvents: events}, nil
}
