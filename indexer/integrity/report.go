package integrity

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"time"
)

// Report lists what is missing in a height range. Written by check, read by recover,
// and recover writes what it could not fix in the same format, so it can be fed back.
type Report struct {
	ChainName  string    `json:"chain_name"`
	FromHeight uint64    `json:"from_height"`
	ToHeight   uint64    `json:"to_height"`
	CreatedAt  time.Time `json:"created_at"`
	// Heights whose blocks and/or validator_block_signing row is missing.
	Heights []HeightGap `json:"heights"`
	// Transactions of stored or missing blocks that are not in transaction_general.
	Transactions []TxGap `json:"transactions"`
	// Stored transactions with message or address_tx rows missing.
	Messages []MessageGap `json:"messages"`
	// Ranges that could not be checked, e.g. because the RPC did not return a block.
	Unchecked []Unchecked `json:"unchecked"`
}

type HeightGap struct {
	Height  uint64 `json:"height"`
	Block   bool   `json:"block"`
	Signing bool   `json:"signing"`
	Error   string `json:"error,omitempty"`
}

type TxGap struct {
	Height uint64 `json:"height"`
	// TxHash is base64, the form the tx RPC endpoint takes.
	TxHash string `json:"tx_hash"`
	Error  string `json:"error,omitempty"`
}

type MessageGap struct {
	Height uint64 `json:"height"`
	TxHash string `json:"tx_hash"`
	// Tables lists the tables without rows for the transaction; recover lists the
	// exact messages it could not store as "table#message_counter".
	Tables []string `json:"tables"`
	Error  string   `json:"error,omitempty"`
}

type Unchecked struct {
	FromHeight uint64 `json:"from_height"`
	ToHeight   uint64 `json:"to_height"`
	Error      string `json:"error"`
}

func newReport(chainName string, fromHeight, toHeight uint64) *Report {
	return &Report{
		ChainName:    chainName,
		FromHeight:   fromHeight,
		ToHeight:     toHeight,
		CreatedAt:    time.Now().UTC(),
		Heights:      []HeightGap{},
		Transactions: []TxGap{},
		Messages:     []MessageGap{},
		Unchecked:    []Unchecked{},
	}
}

// IsClean reports whether nothing is missing and everything was checked.
func (r *Report) IsClean() bool {
	return len(r.Heights) == 0 && len(r.Transactions) == 0 && len(r.Messages) == 0 && len(r.Unchecked) == 0
}

func (r *Report) merge(other *Report) {
	r.Heights = append(r.Heights, other.Heights...)
	r.Transactions = append(r.Transactions, other.Transactions...)
	r.Messages = append(r.Messages, other.Messages...)
	r.Unchecked = append(r.Unchecked, other.Unchecked...)
}

// GapHeights returns every height the report lists something missing for, in order.
func (r *Report) GapHeights() []uint64 {
	set := make(map[uint64]struct{}, len(r.Heights)+len(r.Transactions))
	for _, g := range r.Heights {
		set[g.Height] = struct{}{}
	}
	for _, g := range r.Transactions {
		set[g.Height] = struct{}{}
	}
	for _, g := range r.Messages {
		set[g.Height] = struct{}{}
	}
	heights := make([]uint64, 0, len(set))
	for h := range set {
		heights = append(heights, h)
	}
	slices.Sort(heights)
	return heights
}

// Summary is a one-line description for the logs.
func (r *Report) Summary() string {
	var blocks, signing int
	for _, g := range r.Heights {
		if g.Block {
			blocks++
		}
		if g.Signing {
			signing++
		}
	}
	return fmt.Sprintf("heights %d-%d: %d blocks, %d validator signings, %d transactions, "+
		"%d transactions' messages missing, %d ranges unchecked",
		r.FromHeight, r.ToHeight, blocks, signing, len(r.Transactions), len(r.Messages), len(r.Unchecked))
}

// WriteFile writes the report as indented JSON.
func (r *Report) WriteFile(path string) error {
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal report: %w", err)
	}
	if err := os.WriteFile(path, data, 0644); err != nil {
		return fmt.Errorf("write report: %w", err)
	}
	return nil
}

// ReadReport loads a report written by WriteFile.
func ReadReport(path string) (*Report, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read report: %w", err)
	}
	var r Report
	if err := json.Unmarshal(data, &r); err != nil {
		return nil, fmt.Errorf("parse report %s: %w", path, err)
	}
	return &r, nil
}
