package dataprocessor

import (
	"slices"
	"testing"

	rpcClient "github.com/Cogwheel-Validator/spectra-gnoland-indexer/indexer/rpc_client"
)

func TestTransferAddresses(t *testing.T) {
	const (
		a = "g1wva9nhwqkrfwvgkrdxyv4kvhascx2l2m3xuewj"
		b = "g19hy6x2e0yd5xguwqqqxz8h942ssyupgdxgpcg5"
		c = "g16dkfhygf8ud3r3hn30dpw3vzh2yurxmqzqtt37"
	)
	events := []rpcClient.Event{
		{AtType: "/bank.TransferEvent", Attrs: []rpcClient.EventAttribute{
			{Key: "from", Value: a}, {Key: "to", Value: b}, {Key: "coins", Value: "1ugnot"}}},
		// GRC20 transfer
		{AtType: "/tm.Event", Type: "Transfer", PkgPath: "gno.land/r/demo/foo20", Attrs: []rpcClient.EventAttribute{
			{Key: "token", Value: "foo"}, {Key: "from", Value: b}, {Key: "to", Value: c}, {Key: "value", Value: "5"}}},
		// other realm event naming an address
		{AtType: "/tm.Event", Type: "InvoicePaid", Attrs: []rpcClient.EventAttribute{
			{Key: "from", Value: "g1vt7lg4p58pdw2ala0vs4c2zjgcf6x268fk8wjd"}}},
	}
	got := TransferAddresses(events)
	if want := []string{a, b, c}; !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if TransferAddresses(nil) != nil {
		t.Fatal("expected nil for no events")
	}
}
