// Package eventaddr finds the accounts that transaction events show taking part in a
// transaction, so they can be linked to it in address_tx even when no message names
// them.
//
// Two kinds of events count:
//   - /bank.TransferEvent, emitted by the bank keeper for every coin transfer,
//     including the ones a realm makes for a caller.
//   - /tm.Event of type "Transfer", emitted by GRC20 and GRC721 tokens
//     (gno.land/p/nt/grc20, gno.land/p/nt/grc721). Mint has an empty "from", burn
//     an empty "to".
//
// Only the "from" and "to" values that are valid gno bech32 addresses are taken.
// Realms can emit any event under the name "Transfer", so a value that is not an
// address must not end up in the address table.
package eventaddr

import "github.com/gnolang/gno/tm2/pkg/crypto"

const (
	// BankTransferType is the @type of the bank keeper's transfer event.
	BankTransferType = "/bank.TransferEvent"
	// RealmEventType is the @type of the events realms emit.
	RealmEventType = "/tm.Event"
	// TokenTransferType is the type GRC20 and GRC721 tokens give their transfer events.
	TokenTransferType = "Transfer"
)

// IsTransfer reports whether an event with this @type and type is a transfer.
func IsTransfer(atType, eventType string) bool {
	return atType == BankTransferType || atType == RealmEventType && eventType == TokenTransferType
}

// Collector gathers unique addresses in the order they are first added.
type Collector struct {
	seen map[string]struct{}
	list []string
}

// Add takes one attribute of an event and keeps its value when the event is a
// transfer, the key is "from" or "to" and the value is a valid address.
func (c *Collector) Add(atType, eventType, key, value string) {
	if key != "from" && key != "to" || value == "" || !IsTransfer(atType, eventType) {
		return
	}
	if _, ok := c.seen[value]; ok {
		return
	}
	if _, err := crypto.AddressFromBech32(value); err != nil {
		return
	}
	if c.seen == nil {
		c.seen = make(map[string]struct{})
	}
	c.seen[value] = struct{}{}
	c.list = append(c.list, value)
}

// List returns the collected addresses, nil when there are none.
func (c *Collector) List() []string {
	return c.list
}
