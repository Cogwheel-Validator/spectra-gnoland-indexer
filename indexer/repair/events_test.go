package repair

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	addresscache "github.com/Cogwheel-Validator/spectra-gnoland-indexer/indexer/address_cache"
	rpcClient "github.com/Cogwheel-Validator/spectra-gnoland-indexer/indexer/rpc_client"
	"github.com/Cogwheel-Validator/spectra-gnoland-indexer/pkgs/database/timescaledb"
)

type fakeStore struct {
	txs       []timescaledb.EventTx
	applied   []timescaledb.EventRepair
	failApply bool
}

func (f *fakeStore) HeightBounds(context.Context, string) (uint64, uint64, bool, error) {
	return 1, 100, true, nil
}
func (f *fakeStore) BlockTimeRange(context.Context, string, uint64, uint64) (time.Time, time.Time, bool, error) {
	return time.Unix(0, 0), time.Unix(100, 0), true, nil
}
func (f *fakeStore) RepairCandidates(_ context.Context, _ string, lo, hi uint64, _, _ time.Time) ([]timescaledb.EventTx, error) {
	var out []timescaledb.EventTx
	for _, tx := range f.txs {
		if tx.BlockHeight >= lo && tx.BlockHeight <= hi && (tx.Broken > 0 || len(tx.Addresses) > 0) {
			out = append(out, tx)
		}
	}
	return out, nil
}
func (f *fakeStore) EventTxsByHash(_ context.Context, _ string, hashes [][]byte) ([]timescaledb.EventTx, error) {
	var out []timescaledb.EventTx
	for _, tx := range f.txs {
		for _, h := range hashes {
			if string(h) == string(tx.Hash) {
				out = append(out, tx)
			}
		}
	}
	return out, nil
}
func (f *fakeStore) ApplyEventRepairs(_ context.Context, _ string, r []timescaledb.EventRepair) (int64, int64, error) {
	if f.failApply {
		return 0, 0, errors.New("boom")
	}
	f.applied = append(f.applied, r...)
	var linked int64
	for _, x := range r {
		linked += int64(len(x.Addresses))
	}
	return int64(len(r)), linked, nil
}

type fakeSource map[string]string // base64 hash -> events JSON

func (f fakeSource) GetTx(hash string) (*rpcClient.TxResponse, error) {
	events, ok := f[hash]
	if !ok {
		return nil, errors.New("not found")
	}
	raw := fmt.Sprintf(`{"result":{"hash":%q,"height":"10","tx_result":{"ResponseBase":{"Events":%s}}}}`, hash, events)
	resp := &rpcClient.TxResponse{}
	return resp, json.Unmarshal([]byte(raw), resp)
}

type fakeResolver struct{ calls int }

func (f *fakeResolver) AddressSolver(addresses []string, _ uint8) (addresscache.Resolved, error) {
	f.calls++
	r := addresscache.Resolved{}
	for i, a := range addresses {
		r[a] = int32(i + 1)
	}
	return r, nil
}

const (
	addrA = "g1wva9nhwqkrfwvgkrdxyv4kvhascx2l2m3xuewj"
	addrB = "g19hy6x2e0yd5xguwqqqxz8h942ssyupgdxgpcg5"
)

const transferEvents = `[
 {"@type":"/bank.TransferEvent","from":"` + addrA + `","to":"` + addrB + `","coins":"1ugnot"},
 {"@type":"/tm.Event","type":"X","attrs":[{"key":"k","value":"v"}],"pkg_path":"gno.land/r/x"}]`

func stored(hash string, atTypes ...string) timescaledb.EventTx {
	h, _ := base64.StdEncoding.DecodeString(hash)
	tx := timescaledb.EventTx{Hash: h, BlockHeight: 10, AtTypes: atTypes}
	for _, a := range atTypes {
		if timescaledb.IsBrokenEvent(a, 0) {
			tx.Broken++
		}
	}
	return tx
}

var (
	hashA = base64.StdEncoding.EncodeToString([]byte("aaaa"))
	hashB = base64.StdEncoding.EncodeToString([]byte("bbbb"))
	hashC = base64.StdEncoding.EncodeToString([]byte("cccc"))
)

func TestRunRepairsAndLinks(t *testing.T) {
	store := &fakeStore{txs: []timescaledb.EventTx{
		stored(hashA, "/bank.TransferEvent", "/tm.Event"),
		// RPC returns other events than stored: must not be written.
		stored(hashB, "/bank.TransferEvent"),
		// Not broken: never fetched.
		stored(hashC, "/tm.Event"),
	}}
	source := fakeSource{hashA: transferEvents, hashB: transferEvents}
	resolver := &fakeResolver{}
	res, err := NewEventRepairer(store, source, resolver, "test", Options{}).Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.Broken != 2 || res.Repaired != 1 || res.Linked != 2 || len(res.Failed) != 1 {
		t.Fatalf("unexpected result %+v", res)
	}
	if _, ok := res.Failed[hashB]; !ok {
		t.Fatalf("expected %s to fail verification, failed: %v", hashB, res.Failed)
	}
	if len(store.applied) != 1 {
		t.Fatalf("expected 1 repair, got %d", len(store.applied))
	}
	r := store.applied[0]
	if r.CompressionOn || len(r.TxEvents) != 2 || len(r.TxEvents[0].Attributes) != 3 || len(r.Addresses) != 2 {
		t.Fatalf("unexpected repair %+v", r)
	}
	if res.LastHeight != 100 {
		t.Fatalf("expected last height 100, got %d", res.LastHeight)
	}
}

func TestRunKeepsCompression(t *testing.T) {
	tx := stored(hashA, "/bank.TransferEvent", "/tm.Event")
	tx.CompressionOn = true
	store := &fakeStore{txs: []timescaledb.EventTx{tx}}
	_, err := NewEventRepairer(store, fakeSource{hashA: transferEvents}, &fakeResolver{}, "test", Options{}).
		Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(store.applied) != 1 || !store.applied[0].CompressionOn ||
		len(store.applied[0].TxEventsCompressed) == 0 || store.applied[0].TxEvents != nil {
		t.Fatalf("expected a compressed repair, got %+v", store.applied)
	}
}

func TestDryRunWritesNothing(t *testing.T) {
	store := &fakeStore{txs: []timescaledb.EventTx{stored(hashA, "/bank.TransferEvent", "/tm.Event")}}
	resolver := &fakeResolver{}
	res, err := NewEventRepairer(store, fakeSource{hashA: transferEvents}, resolver, "test",
		Options{DryRun: true}).Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.Repaired != 1 || len(store.applied) != 0 || resolver.calls != 0 {
		t.Fatalf("dry run wrote: result %+v, applied %d, resolver calls %d", res, len(store.applied), resolver.calls)
	}
}

func TestUnchangedWhenRPCHasNoData(t *testing.T) {
	store := &fakeStore{txs: []timescaledb.EventTx{stored(hashA, "/bank.TransferEvent")}}
	source := fakeSource{hashA: `[{"@type":"/bank.TransferEvent"}]`}
	res, err := NewEventRepairer(store, source, &fakeResolver{}, "test", Options{}).Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.Unchanged != 1 || len(store.applied) != 0 {
		t.Fatalf("expected unchanged, got %+v", res)
	}
}

func TestApplyFailureStops(t *testing.T) {
	store := &fakeStore{failApply: true, txs: []timescaledb.EventTx{stored(hashA, "/bank.TransferEvent", "/tm.Event")}}
	res, err := NewEventRepairer(store, fakeSource{hashA: transferEvents}, &fakeResolver{}, "test", Options{Window: 5}).
		Run(context.Background())
	if err == nil {
		t.Fatal("expected an error")
	}
	if res.LastHeight != 5 { // heights 1-5 done, failed in window 6-10
		t.Fatalf("expected last height 5, got %d", res.LastHeight)
	}
}

func TestRunHashes(t *testing.T) {
	store := &fakeStore{txs: []timescaledb.EventTx{
		stored(hashA, "/bank.TransferEvent", "/tm.Event"),
		stored(hashC, "/tm.Event"),
	}}
	res, err := NewEventRepairer(store, fakeSource{hashA: transferEvents}, &fakeResolver{}, "test", Options{}).
		RunHashes(context.Background(), []string{hashA, hashB, hashC})
	if err != nil {
		t.Fatal(err)
	}
	if res.Broken != 1 || res.Repaired != 1 || len(res.Failed) != 1 {
		t.Fatalf("unexpected result %+v", res)
	}
	if _, err := NewEventRepairer(store, fakeSource{}, &fakeResolver{}, "test", Options{}).
		RunHashes(context.Background(), []string{"not base64!"}); err == nil {
		t.Fatal("expected an error for a bad hash")
	}
}

func TestLinkOnlyUsesStoredEvents(t *testing.T) {
	// Intact GRC20 transfer: linked from the stored events, never fetched.
	tx := stored(hashC, "/tm.Event")
	tx.Addresses = []string{addrA, addrB}
	store := &fakeStore{txs: []timescaledb.EventTx{tx}}
	res, err := NewEventRepairer(store, fakeSource{}, &fakeResolver{}, "test", Options{}).Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.LinkOnly != 1 || res.Broken != 0 || res.Linked != 2 || len(res.Failed) != 0 {
		t.Fatalf("unexpected result %+v", res)
	}
	if r := store.applied[0]; r.UpdateEvents || r.TxEvents != nil || len(r.Addresses) != 2 {
		t.Fatalf("link-only repair must not rewrite events: %+v", r)
	}
}

func TestUnchangedStillLinksStoredAddresses(t *testing.T) {
	tx := stored(hashA, "/bank.TransferEvent", "/tm.Event")
	tx.Addresses = []string{addrA}
	store := &fakeStore{txs: []timescaledb.EventTx{tx}}
	source := fakeSource{hashA: `[{"@type":"/bank.TransferEvent"},{"@type":"/tm.Event","type":"Transfer"}]`}
	res, err := NewEventRepairer(store, source, &fakeResolver{}, "test", Options{}).Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.Unchanged != 1 || len(store.applied) != 1 || store.applied[0].UpdateEvents {
		t.Fatalf("unexpected result %+v, applied %+v", res, store.applied)
	}
}
