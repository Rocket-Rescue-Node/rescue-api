package external

import (
	"context"
	"sync"
	"testing"

	proxy "github.com/Rocket-Rescue-Node/rescue-proxy/pb"
	"github.com/ethereum/go-ethereum/common"
	"go.uber.org/zap"
	"google.golang.org/grpc"
)

type stubAPIClient struct {
	proxy.ApiClient
	resp *proxy.ValidateEIP1271Response
}

func (s *stubAPIClient) ValidateEIP1271(context.Context, *proxy.ValidateEIP1271Request, ...grpc.CallOption) (*proxy.ValidateEIP1271Response, error) {
	return s.resp, nil
}

func TestRescueProxyAPIClientConcurrencyAndErrors(t *testing.T) {
	c := NewRescueProxyAPIClient(zap.NewNop(), "127.0.0.1:1", false)
	defer c.Close()

	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			if i%2 == 0 {
				if _, err := c.ensureConnection(); err != nil {
					t.Errorf("ensureConnection: %v", err)
				}
			} else {
				_ = c.Close()
			}
		})
	}
	wg.Wait()

	if _, err := c.ensureConnection(); err != nil {
		t.Fatalf("ensureConnection: %v", err)
	}
	hash, sig, addr := common.Hash{}, []byte{0x01}, common.Address{}
	for _, tc := range []struct {
		name      string
		resp      *proxy.ValidateEIP1271Response
		wantValid bool
		wantErr   bool
	}{
		{"valid", &proxy.ValidateEIP1271Response{Valid: true}, true, false},
		{"no data", &proxy.ValidateEIP1271Response{Error: eip1271NoDataErr}, false, false},
		{"bad data", &proxy.ValidateEIP1271Response{Error: eip1271BadDataErr}, false, false},
		{"internal EL", &proxy.ValidateEIP1271Response{Error: "an internal error occurred, please contact the maintainers"}, false, true},
		{"unknown", &proxy.ValidateEIP1271Response{Error: "upstream timeout"}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c.client = &stubAPIClient{resp: tc.resp}
			valid, err := c.ValidateEIP1271(t.Context(), &hash, &sig, &addr)
			if valid != tc.wantValid || (err != nil) != tc.wantErr {
				t.Fatalf("got (valid=%v, err=%v), want (valid=%v, wantErr=%v)", valid, err, tc.wantValid, tc.wantErr)
			}
		})
	}
}
