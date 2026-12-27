package tasks

import (
	"context"

	"github.com/Rocket-Rescue-Node/rescue-api/external"
	"github.com/Rocket-Rescue-Node/rescue-api/models"
	"go.uber.org/zap"
)

// UpdateWithdrawalAddressesTask refreshes eligible validator withdrawal addresses
// from the Rescue Proxy API.
type UpdateWithdrawalAddressesTask struct {
	rescueProxyAddr     string
	withdrawalAddresses *models.NodeRegistry
	secureGRPC          bool
	logger              *zap.Logger

	fetchAddresses func(context.Context) ([][]byte, error)
}

func NewUpdateWithdrawalAddressesTask(
	proxy string,
	withdrawalAddresses *models.NodeRegistry,
	secureGRPC bool,
	logger *zap.Logger,
) *UpdateWithdrawalAddressesTask {
	t := &UpdateWithdrawalAddressesTask{
		rescueProxyAddr:     proxy,
		withdrawalAddresses: withdrawalAddresses,
		secureGRPC:          secureGRPC,
		logger:              logger,
	}
	t.fetchAddresses = func(ctx context.Context) ([][]byte, error) {
		client := external.NewRescueProxyAPIClient(t.logger, t.rescueProxyAddr, t.secureGRPC)
		defer client.Close()
		return client.GetWithdrawalAddresses(ctx)
	}
	return t
}

func (t *UpdateWithdrawalAddressesTask) updateUsingRescueProxy(ctx context.Context) error {
	t.logger.Info("Updating Withdrawal Address registry...")

	addresses, err := t.fetchAddresses(ctx)
	if err != nil {
		if ctx.Err() == nil {
			t.logger.Warn("Failed to update Withdrawal Address registry", zap.Error(err))
		}
		return err
	}
	newList, err := parseAddresses(addresses)
	if err != nil {
		t.logger.Warn("Invalid withdrawal address from rescue-proxy", zap.Error(err))
		return err
	}
	if len(newList) == 0 {
		t.logger.Warn("Ignoring empty withdrawal address list from rescue-proxy")
		return errEmptyRegistrySnapshot
	}
	t.withdrawalAddresses.Replace(newList)

	t.logger.Info("Withdrawal Address registry successfully updated")

	return nil
}

func (t *UpdateWithdrawalAddressesTask) Run(ctx context.Context) {
	runRefreshLoop(ctx, t.updateUsingRescueProxy, func() {
		t.logger.Info("Update withdrawal addresses task stopped")
	})
}
