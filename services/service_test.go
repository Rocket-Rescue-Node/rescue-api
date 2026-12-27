package services

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/Rocket-Rescue-Node/credentials"
	"github.com/Rocket-Rescue-Node/credentials/pb"
	"github.com/Rocket-Rescue-Node/rescue-api/database"
	"github.com/Rocket-Rescue-Node/rescue-api/models"
	authz "github.com/Rocket-Rescue-Node/rescue-api/models/authorization"
	"github.com/ethereum/go-ethereum/common"
	"go.uber.org/zap"
)

func TestValidateSignedRequestEIP1271Fallback(t *testing.T) {
	svc, err := setupTestService(t)
	if err != nil {
		t.Fatalf("setupTestService: %v", err)
	}
	if err := svc.Init(); err != nil {
		t.Fatalf("svc.Init: %v", err)
	}
	defer svc.Deinit()

	node, err := createTestNode(svc, true)
	if err != nil {
		t.Fatalf("createTestNode: %v", err)
	}
	msg := []byte(fmt.Sprintf("Rescue Node %d", time.Now().Unix()))
	contractSig := bytes.Repeat([]byte{0xab}, 130)
	rpcErr := errors.New("rpc unavailable")

	for _, tc := range []struct {
		name    string
		sig     []byte
		valid   bool
		rpcErr  error
		wantRPC bool
		wantErr error
	}{
		{"valid contract sig", contractSig, true, nil, true, nil},
		{"rejected contract sig", contractSig, false, nil, true, &AuthenticationError{}},
		{"backend error", contractSig, false, rpcErr, true, rpcErr},
		{"oversized sig", make([]byte, maxSignatureSize+1), false, nil, false, &AuthenticationError{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			svc.rescueProxyClient = &stubEIP1271{fn: func(_ context.Context, _ *common.Hash, gotSig *[]byte, gotAddr *common.Address) (bool, error) {
				called = true
				if !bytes.Equal(*gotSig, tc.sig) || *gotAddr != *node.Address {
					t.Errorf("unexpected args to ValidateEIP1271")
				}
				return tc.valid, tc.rpcErr
			}}
			_, err := svc.validateSignedRequest(t.Context(), msg, tc.sig, *node.Address, pb.OperatorType_OT_ROCKETPOOL)
			if (tc.wantErr == nil && err != nil) || (tc.wantErr != nil && !errors.Is(err, tc.wantErr)) {
				t.Fatalf("got err %v, want %v", err, tc.wantErr)
			}
			if called != tc.wantRPC {
				t.Fatalf("ValidateEIP1271 called = %v, want %v", called, tc.wantRPC)
			}
		})
	}

	// Canceled request context stops waiting for an EIP-1271 semaphore slot.
	for range cap(svc.eip1271Sem) {
		svc.eip1271Sem <- struct{}{}
	}
	defer func() {
		for range cap(svc.eip1271Sem) {
			<-svc.eip1271Sem
		}
	}()
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := svc.validateSignedRequest(canceledCtx, msg, contractSig, *node.Address, pb.OperatorType_OT_ROCKETPOOL); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled ctx: got %v, want context.Canceled", err)
	}
}

func TestDBErrorHandlingAndStatsFilters(t *testing.T) {
	svc, err := setupTestService(t)
	if err != nil {
		t.Fatalf("setupTestService: %v", err)
	}
	if err := svc.Init(); err != nil {
		t.Fatalf("svc.Init: %v", err)
	}
	defer svc.Deinit()

	node, err := createTestNode(svc, true)
	if err != nil {
		t.Fatalf("createTestNode: %v", err)
	}
	now := time.Now().Unix()

	for _, row := range [][3]int64{
		{now - 10, int64(models.CredentialIssued), int64(pb.OperatorType_OT_ROCKETPOOL)},
		{now - 5, int64(models.CredentialRevoked), int64(pb.OperatorType_OT_ROCKETPOOL)},
		{now + 60, int64(models.CredentialIssued), int64(pb.OperatorType_OT_ROCKETPOOL)},
	} {
		if _, err := svc.db.Exec(
			`INSERT INTO credential_events (node_id, timestamp, type, operator_type) VALUES (?, ?, ?, ?);`,
			node.Address.Bytes(), row[0], row[1], row[2],
		); err != nil {
			t.Fatalf("seed event: %v", err)
		}
	}

	stats, err := svc.GetLifetimeStats()
	if err != nil || stats.AccessGrantedRocketpool != 2 || stats.Periods.Week.AccessGranted != 1 || stats.Periods.Year.AccessGranted != 1 {
		t.Fatalf("unexpected stats: %+v (err=%v)", stats, err)
	}

	// Future credential event blocks issuance.
	msg := []byte(fmt.Sprintf("Rescue Node %d", now))
	sig, err := node.Sign(msg)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	if cred, err := svc.CreateCredentialWithRetry(t.Context(), msg, sig, *node.Address, pb.OperatorType_OT_ROCKETPOOL); err == nil || cred != nil {
		t.Fatalf("expected error when future credential exists, got (%v, %v)", cred, err)
	}

	// Corrupted timestamp returns a scan error from GetOperatorInfo.
	if _, err := svc.db.Exec(
		`INSERT INTO credential_events (node_id, timestamp, type, operator_type) VALUES (?, ?, ?, ?);`,
		node.Address.Bytes(), float64(now)-0.5, models.CredentialIssued, pb.OperatorType_OT_ROCKETPOOL,
	); err != nil {
		t.Fatalf("insert corrupt row: %v", err)
	}
	if info, err := svc.GetOperatorInfo(t.Context(), msg, sig, *node.Address, pb.OperatorType_OT_ROCKETPOOL); err == nil || info != nil {
		t.Fatalf("expected scan error from GetOperatorInfo, got (%v, %v)", info, err)
	}

	// Dropping authorization_rules fails closed with an error.
	if _, err := svc.db.Exec(`DROP TABLE authorization_rules;`); err != nil {
		t.Fatalf("drop table: %v", err)
	}
	if ok, err := svc.isNodeAuthorized(t.Context(), nil, node.Address, authz.CredentialService); ok || err == nil {
		t.Fatalf("expected (false, err) on missing table, got (%v, %v)", ok, err)
	}
}

func TestMigrateLegacySchemaAndRollback(t *testing.T) {
	db, err := database.Open(filepath.Join(t.TempDir(), "legacy.sqlite3"))
	if err != nil {
		t.Fatalf("database.Open: %v", err)
	}
	defer db.Close()

	node := common.HexToAddress("0x0000000000000000000000000000000000000042")
	if _, err := db.Exec(`
		CREATE TABLE credential_events (
			node_id BLOB(20) NOT NULL, timestamp INTEGER NOT NULL,
			type INTEGER CHECK (type >= 0 AND type <= 1) NOT NULL,
			PRIMARY KEY (node_id, timestamp)
		);
		INSERT INTO credential_events (node_id, timestamp, type) VALUES (?, 1700000000, 0);
		CREATE VIEW v_block_rename AS SELECT node_id FROM credential_events;
	`, node.Bytes()); err != nil {
		t.Fatalf("seed legacy schema: %v", err)
	}

	svc := NewService(&ServiceConfig{
		DB: db, CM: credentials.NewCredentialManager([]byte("test")),
		Nodes: models.NewNodeRegistry(NodeRegistryMaxAge), WithdrawalAddresses: models.NewNodeRegistry(NodeRegistryMaxAge),
		Logger: zap.NewNop(),
	})
	if err := svc.createTables(); err == nil {
		t.Fatal("expected migration failure while view blocks rename")
	}
	var copyCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name = '_credential_events_copy';`).Scan(&copyCount); err != nil || copyCount != 0 {
		t.Fatalf("expected rollback to remove copy table, count=%d err=%v", copyCount, err)
	}

	if _, err := db.Exec(`DROP VIEW v_block_rename;`); err != nil {
		t.Fatalf("drop view: %v", err)
	}
	if err := svc.createTables(); err != nil {
		t.Fatalf("createTables retry: %v", err)
	}
	var ot int
	if err := db.QueryRow(`SELECT operator_type FROM credential_events WHERE node_id = ?;`, node.Bytes()).Scan(&ot); err != nil || ot != 0 {
		t.Fatalf("migrated operator_type = %d (err=%v), want 0", ot, err)
	}
}
