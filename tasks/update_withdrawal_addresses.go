package tasks

import (
	"time"

	"github.com/Rocket-Rescue-Node/rescue-api/external"
	"github.com/Rocket-Rescue-Node/rescue-api/models"
	"go.uber.org/zap"
)

// UpdateWithdrawalAddressesTask refreshes eligible validator withdrawal addresses
// from the Rescue Proxy API.
type UpdateWithdrawalAddressesTask struct {
	rescueProxyAddr     string
	withdrawalAddresses *models.NodeRegistry
	done                chan bool
	secureGRPC          bool
	logger              *zap.Logger

	fetchAddresses func() ([][]byte, error)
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
		done:                make(chan bool),
		secureGRPC:          secureGRPC,
		logger:              logger,
	}
	t.fetchAddresses = func() ([][]byte, error) {
		client := external.NewRescueProxyAPIClient(t.logger, t.rescueProxyAddr, t.secureGRPC)
		defer client.Close()
		return client.GetWithdrawalAddresses()
	}
	return t
}

func (t *UpdateWithdrawalAddressesTask) updateUsingRescueProxy() error {
	t.logger.Info("Updating Withdrawal Address registry...")

	addresses, err := t.fetchAddresses()
	if err != nil {
		t.logger.Warn("Failed to update Withdrawal Address registry", zap.Error(err))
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
	t.withdrawalAddresses.Replace(newList, time.Now())

	t.logger.Info("Withdrawal Address registry successfully updated")

	return nil
}

func (t *UpdateWithdrawalAddressesTask) Run() {
	runRefreshLoop(t.done, t.updateUsingRescueProxy, func() {
		t.logger.Info("Update withdrawal addresses task stopped")
	})
}

func (t *UpdateWithdrawalAddressesTask) Stop() error {
	t.done <- true
	return nil
}
