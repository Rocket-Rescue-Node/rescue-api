package tasks

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/Rocket-Rescue-Node/rescue-api/external"
	"github.com/Rocket-Rescue-Node/rescue-api/models"
	"github.com/ethereum/go-ethereum/common"
	"go.uber.org/zap"
)

const (
	taskInitialDelay    = 1 * time.Second
	taskRetryInterval   = 30 * time.Second
	taskRefreshInterval = 5 * time.Minute
)

var errEmptyRegistrySnapshot = errors.New("empty registry snapshot from rescue-proxy")

func runRefreshLoop(ctx context.Context, update func(context.Context) error, onStop func()) {
	ticker := time.NewTicker(taskInitialDelay)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			onStop()
			return
		case <-ticker.C:
			err := update(ctx)
			if ctx.Err() != nil {
				onStop()
				return
			}
			if err != nil {
				ticker.Reset(taskRetryInterval)
				continue
			}
			ticker.Reset(taskRefreshInterval)
		}
	}
}

func parseAddresses(raw [][]byte) ([]models.NodeID, error) {
	out := make([]models.NodeID, 0, len(raw))
	for i, b := range raw {
		if len(b) != common.AddressLength {
			return nil, fmt.Errorf("invalid address length at index %d: got %d, want %d", i, len(b), common.AddressLength)
		}
		out = append(out, common.BytesToAddress(b))
	}
	return out, nil
}

// UpdateNodesTask periodically updates the registry of known Rocket Pool nodes.
// It uses the Rescue Proxy to retrieve the list of nodes.
type UpdateNodesTask struct {
	rescueProxyAddr string
	nodes           *models.NodeRegistry
	secureGRPC      bool
	logger          *zap.Logger

	fetchNodes func(context.Context) ([][]byte, error)
}

func NewUpdateNodesTask(
	proxy string,
	nodes *models.NodeRegistry,
	secureGRPC bool,
	logger *zap.Logger,
) *UpdateNodesTask {
	t := &UpdateNodesTask{
		rescueProxyAddr: proxy,
		nodes:           nodes,
		secureGRPC:      secureGRPC,
		logger:          logger,
	}
	t.fetchNodes = func(ctx context.Context) ([][]byte, error) {
		client := external.NewRescueProxyAPIClient(t.logger, t.rescueProxyAddr, t.secureGRPC)
		defer client.Close()
		return client.GetRocketPoolNodes(ctx)
	}
	return t
}

// updateUsingRescueProxy updates the node registry using the Rescue Proxy API.
func (t *UpdateNodesTask) updateUsingRescueProxy(ctx context.Context) error {
	src := "rescue-proxy"
	t.logger.Info("Updating Rocket Pool node registry...", zap.String("source", src))

	nodes, err := t.fetchNodes(ctx)
	if err != nil {
		if ctx.Err() == nil {
			t.logger.Warn("Failed to update node registry", zap.String("source", src), zap.Error(err))
		}
		return err
	}
	newList, err := parseAddresses(nodes)
	if err != nil {
		t.logger.Warn("Invalid node address from rescue-proxy", zap.String("source", src), zap.Error(err))
		return err
	}
	if len(newList) == 0 {
		t.logger.Warn("Ignoring empty node list from rescue-proxy", zap.String("source", src))
		return errEmptyRegistrySnapshot
	}
	t.nodes.Replace(newList)

	t.logger.Info("Node registry successfully updated", zap.String("source", src))

	return nil
}

func (t *UpdateNodesTask) Run(ctx context.Context) {
	runRefreshLoop(ctx, t.updateUsingRescueProxy, func() {
		t.logger.Info("Update nodes task stopped")
	})
}
