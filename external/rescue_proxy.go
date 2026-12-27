package external

import (
	"context"
	"crypto/tls"
	"errors"
	"sync"
	"time"

	proxy "github.com/Rocket-Rescue-Node/rescue-proxy/pb"
	"github.com/ethereum/go-ethereum/common"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
)

// Wallet-level rejection strings from rescue-proxy/executionlayer.
// Other response errors (such as InternalError) indicate backend failures.
const (
	eip1271NoDataErr  = "no data were returned from the EVM, did you pass the correct smart contract wallet address?"
	eip1271BadDataErr = "the evm returned data with an unexpected length, did you pass the correct smart contract wallet address?"
)

type RescueProxyAPIClient struct {
	address string
	secure  bool
	logger  *zap.Logger

	mu     sync.Mutex
	conn   *grpc.ClientConn
	client proxy.ApiClient
}

func NewRescueProxyAPIClient(logger *zap.Logger, address string, secure bool) *RescueProxyAPIClient {
	return &RescueProxyAPIClient{
		address: address,
		secure:  secure,
		logger:  logger,
	}
}

func (c *RescueProxyAPIClient) connectLocked() error {
	var err error

	c.logger.Debug("connecting to rescue-proxy", zap.Bool("tls", c.secure))
	var transportCredentials credentials.TransportCredentials
	if !c.secure {
		transportCredentials = insecure.NewCredentials()
	} else {
		// An empty TLS config will use the system's root CAs.
		transportCredentials = credentials.NewTLS(&tls.Config{})
	}

	if c.conn, err = grpc.NewClient(
		c.address,
		grpc.WithTransportCredentials(transportCredentials),
	); err != nil {
		return err
	}
	c.client = proxy.NewApiClient(c.conn)
	c.logger.Debug("created rescue-proxy channel", zap.String("address", c.address))
	return nil
}

func (c *RescueProxyAPIClient) ensureConnection() (proxy.ApiClient, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.conn == nil || c.client == nil {
		c.logger.Debug("not yet connected - connecting", zap.String("address", c.address))
		if err := c.connectLocked(); err != nil {
			return nil, err
		}
	}

	return c.client, nil
}

func (c *RescueProxyAPIClient) GetRocketPoolNodes(ctx context.Context) ([][]byte, error) {
	client, err := c.ensureConnection()
	if err != nil {
		return nil, err
	}
	c.logger.Debug("requesting rp nodes")
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	r, err := client.GetRocketPoolNodes(ctx, &proxy.RocketPoolNodesRequest{})
	if err != nil {
		return nil, err
	}
	return r.GetNodeIds(), nil
}

func (c *RescueProxyAPIClient) GetWithdrawalAddresses(ctx context.Context) ([][]byte, error) {
	client, err := c.ensureConnection()
	if err != nil {
		return nil, err
	}
	c.logger.Debug("requesting solo validator withdrawal addresses")
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	r, err := client.GetSoloValidators(ctx, &proxy.SoloValidatorsRequest{})
	if err != nil {
		return nil, err
	}
	return r.GetWithdrawalAddresses(), nil
}

func (c *RescueProxyAPIClient) ValidateEIP1271(ctx context.Context, dataHash *common.Hash, signature *[]byte, address *common.Address) (bool, error) {
	client, err := c.ensureConnection()
	if err != nil {
		return false, err
	}
	c.logger.Debug("requesting eip1271 validation")
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	r, err := client.ValidateEIP1271(ctx, &proxy.ValidateEIP1271Request{
		DataHash:  dataHash.Bytes(),
		Signature: *signature,
		Address:   address.Bytes(),
	})
	if err != nil {
		return false, err
	}
	if rErr := r.GetError(); rErr != "" {
		if rErr == eip1271NoDataErr || rErr == eip1271BadDataErr {
			c.logger.Warn("EIP-1271 signature rejected",
				zap.String("address", address.Hex()),
				zap.String("reason", rErr),
			)
			return false, nil
		}
		return false, errors.New(rErr)
	}
	return r.GetValid(), nil
}

func (c *RescueProxyAPIClient) Close() error {
	c.mu.Lock()
	conn := c.conn
	c.conn = nil
	c.client = nil
	c.mu.Unlock()

	if conn == nil {
		return nil
	}
	return conn.Close()
}
