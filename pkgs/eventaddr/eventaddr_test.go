package eventaddr

import (
	"slices"
	"testing"
)

const (
	addrA = "g1wva9nhwqkrfwvgkrdxyv4kvhascx2l2m3xuewj"
	addrB = "g19hy6x2e0yd5xguwqqqxz8h942ssyupgdxgpcg5"
	addrC = "g16dkfhygf8ud3r3hn30dpw3vzh2yurxmqzqtt37"
)

func TestCollector(t *testing.T) {
	var c Collector
	// bank transfer
	c.Add(BankTransferType, "", "from", addrA)
	c.Add(BankTransferType, "", "to", addrB)
	c.Add(BankTransferType, "", "coins", "1ugnot")
	// GRC20 mint: empty from
	c.Add(RealmEventType, TokenTransferType, "from", "")
	c.Add(RealmEventType, TokenTransferType, "to", addrC)
	// duplicate
	c.Add(RealmEventType, TokenTransferType, "from", addrA)
	// not a transfer event
	c.Add(RealmEventType, "Approval", "from", "g1vt7lg4p58pdw2ala0vs4c2zjgcf6x268fk8wjd")
	c.Add("/tm.StorageDepositEvent", "", "to", "g1vt7lg4p58pdw2ala0vs4c2zjgcf6x268fk8wjd")
	// realm emitting junk under "Transfer"
	c.Add(RealmEventType, TokenTransferType, "to", "alice")
	c.Add(RealmEventType, TokenTransferType, "to", "g1wva9nhwqkrfwvgkrdxyv4kvhascx2l2m3xuewX")

	if want := []string{addrA, addrB, addrC}; !slices.Equal(c.List(), want) {
		t.Fatalf("got %v, want %v", c.List(), want)
	}
	var empty Collector
	if empty.List() != nil {
		t.Fatal("expected nil")
	}
}
