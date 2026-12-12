package rpcclient

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
)

// Named structs for TxResponse
type EventAttribute struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// Event is one transaction event.
//
// Only /tm.Event (the events realms emit) has its data in "attrs". The other
// typed events, such as /bank.TransferEvent ("from", "to", "coins") and
// /tm.StorageDepositEvent ("bytes_delta", "fee_delta"), have their fields at the
// top level instead. UnmarshalJSON keeps those fields as attributes, so no
// event loses its data, including typed events added to gno later.
type Event struct {
	AtType  string           `json:"@type"`
	Type    string           `json:"type"`
	Attrs   []EventAttribute `json:"attrs"`
	PkgPath string           `json:"pkg_path"`
}

// UnmarshalJSON decodes the known fields and appends every other top-level field to
// Attrs, in the order it appears. String values are kept as they are, any other
// value as its compact JSON text, and null as an empty string.
func (e *Event) UnmarshalJSON(data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	if tok == nil { // null
		return nil
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return fmt.Errorf("event: expected a JSON object, got %v", tok)
	}

	*e = Event{}
	var extra []EventAttribute
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return err
		}
		key, _ := keyTok.(string)
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return fmt.Errorf("event field %q: %w", key, err)
		}

		var target any
		switch key {
		case "@type":
			target = &e.AtType
		case "type":
			target = &e.Type
		case "attrs":
			target = &e.Attrs
		case "pkg_path":
			target = &e.PkgPath
		default:
			value, err := rawEventValue(raw)
			if err != nil {
				return fmt.Errorf("event field %q: %w", key, err)
			}
			extra = append(extra, EventAttribute{Key: key, Value: value})
			continue
		}
		if err := json.Unmarshal(raw, target); err != nil {
			return fmt.Errorf("event field %q: %w", key, err)
		}
	}
	if _, err := dec.Token(); err != nil { // closing '}'
		return err
	}
	e.Attrs = append(e.Attrs, extra...)
	return nil
}

// rawEventValue turns a JSON value into an attribute value.
func rawEventValue(raw json.RawMessage) (string, error) {
	raw = bytes.TrimSpace(raw)
	switch {
	case len(raw) == 0 || bytes.Equal(raw, []byte("null")):
		return "", nil
	case raw[0] == '"':
		var s string
		err := json.Unmarshal(raw, &s)
		return s, err
	default:
		var buf bytes.Buffer
		if err := json.Compact(&buf, raw); err != nil {
			return "", err
		}
		return buf.String(), nil
	}
}

type ResponseBase struct {
	Error  any     `json:"Error"`
	Data   string  `json:"Data"`
	Events []Event `json:"Events"`
	Log    string  `json:"Log"`
	Info   string  `json:"Info"`
}

type TxResult struct {
	ResponseBase ResponseBase `json:"ResponseBase"`
	GasWanted    string       `json:"GasWanted"`
	GasUsed      string       `json:"GasUsed"`
}

type TxResultData struct {
	Hash     string   `json:"hash"`
	Height   string   `json:"height"`
	Index    int      `json:"index"`
	TxResult TxResult `json:"tx_result"`
	Tx       string   `json:"tx"`
}

type TxResponse struct {
	Jsonrpc string        `json:"jsonrpc"`
	ID      int           `json:"id"`
	Error   *JsonRpcError `json:"error,omitempty"`
	Result  TxResultData  `json:"result"`
}

// Helper methods for TxResponse to safely access nested data
func (tr *TxResponse) GetHash() string {
	if tr == nil {
		return ""
	}
	return tr.Result.Hash
}

func (tr *TxResponse) GetHeight() (uint64, error) {
	if tr == nil {
		return 0, fmt.Errorf("TxResponse is nil")
	}
	return strconv.ParseUint(tr.Result.Height, 10, 64)
}

func (tr *TxResponse) GetEvents() []Event {
	if tr == nil {
		return nil
	}
	return tr.Result.TxResult.ResponseBase.Events
}

func (tr *TxResponse) GetGasWanted() (uint64, error) {
	if tr == nil {
		return 0, fmt.Errorf("TxResponse is nil")
	}
	return strconv.ParseUint(tr.Result.TxResult.GasWanted, 10, 64)
}

func (tr *TxResponse) GetGasUsed() (uint64, error) {
	if tr == nil {
		return 0, fmt.Errorf("TxResponse is nil")
	}
	return strconv.ParseUint(tr.Result.TxResult.GasUsed, 10, 64)
}

func (tr *TxResponse) GetTx() string {
	if tr == nil {
		return ""
	}
	return tr.Result.Tx
}

func (tr *TxResponse) GetIndex() int {
	if tr == nil {
		return 0
	}
	return tr.Result.Index
}

func (tr *TxResponse) IsValid() bool {
	return tr != nil && tr.Error == nil
}

func (tr *TxResponse) HasError() bool {
	return tr != nil && tr.Result.TxResult.ResponseBase.Error != nil
}
