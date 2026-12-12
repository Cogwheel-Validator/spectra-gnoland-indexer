package mainoperator

import (
	"github.com/Cogwheel-Validator/spectra-gnoland-indexer/indexer/repair"
	rpcClient "github.com/Cogwheel-Validator/spectra-gnoland-indexer/indexer/rpc_client"
)

// EventRepairer returns the repairer for events older indexers stored without data.
// It reads and writes through the indexer's database pool, RPC client and address cache.
func (t *IntegrityTools) EventRepairer(opts repair.Options) *repair.EventRepairer {
	return repair.NewEventRepairer(t.mc.db, txSource{t.mc.gnoRpcClient}, t.mc.addressCache, t.ChainName, opts)
}

// txSource adapts the RPC client to repair.Source. GetTx returns a typed
// *RpcStringError, which must not be passed on as a non-nil error interface when nil.
type txSource struct {
	client *rpcClient.RateLimitedRpcClient
}

func (s txSource) GetTx(hash string) (*rpcClient.TxResponse, error) {
	resp, err := s.client.GetTx(hash)
	if err != nil {
		return nil, err
	}
	return resp, nil
}
