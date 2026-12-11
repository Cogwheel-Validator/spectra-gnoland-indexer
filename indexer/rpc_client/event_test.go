package rpcclient

import (
	"encoding/json"
	"testing"
)

// Events of testnet tx 30NcutBZ7kS/SnxtbTO4NQzaXNEqMd4M4MpLm42uIsU= (shortened).
const typedEventsJSON = `[
 {"@type":"/bank.TransferEvent","from":"g1wva9nhwqkrfwvgkrdxyv4kvhascx2l2m3xuewj",
  "to":"g19hy6x2e0yd5xguwqqqxz8h942ssyupgdxgpcg5","coins":"10000000ugnot"},
 {"@type":"/tm.Event","type":"InvoicePaid","attrs":[{"key":"id","value":"1"}],
  "pkg_path":"gno.land/r/g16dkfhygf8ud3r3hn30dpw3vzh2yurxmqzqtt37/invoices"},
 {"@type":"/tm.StorageDepositEvent","bytes_delta":"20","fee_delta":"2000ugnot",
  "pkg_path":"gno.land/r/g16dkfhygf8ud3r3hn30dpw3vzh2yurxmqzqtt37/invoices"},
 {"@type":"/x.Future","n":5,"obj":{"a": [1, 2]},"nothing":null,"attrs":null}
]`

func TestEventUnmarshalKeepsTopLevelFields(t *testing.T) {
	var events []Event
	if err := json.Unmarshal([]byte(typedEventsJSON), &events); err != nil {
		t.Fatal(err)
	}
	want := [][]EventAttribute{
		{{"from", "g1wva9nhwqkrfwvgkrdxyv4kvhascx2l2m3xuewj"},
			{"to", "g19hy6x2e0yd5xguwqqqxz8h942ssyupgdxgpcg5"}, {"coins", "10000000ugnot"}},
		{{"id", "1"}},
		{{"bytes_delta", "20"}, {"fee_delta", "2000ugnot"}},
		{{"n", "5"}, {"obj", `{"a":[1,2]}`}, {"nothing", ""}},
	}
	if len(events) != len(want) {
		t.Fatalf("got %d events, want %d", len(events), len(want))
	}
	for i, e := range events {
		if len(e.Attrs) != len(want[i]) {
			t.Fatalf("event %d: got attrs %v, want %v", i, e.Attrs, want[i])
		}
		for j := range e.Attrs {
			if e.Attrs[j] != want[i][j] {
				t.Errorf("event %d attr %d: got %v, want %v", i, j, e.Attrs[j], want[i][j])
			}
		}
	}
	if events[1].Type != "InvoicePaid" || events[1].AtType != "/tm.Event" ||
		events[2].PkgPath != "gno.land/r/g16dkfhygf8ud3r3hn30dpw3vzh2yurxmqzqtt37/invoices" {
		t.Errorf("known fields not decoded: %+v", events)
	}
}

func TestEventUnmarshalNullAndInvalid(t *testing.T) {
	var e Event
	if err := json.Unmarshal([]byte(`null`), &e); err != nil {
		t.Fatalf("null: %v", err)
	}
	if err := json.Unmarshal([]byte(`"x"`), &e); err == nil {
		t.Fatal("expected an error for a non-object event")
	}
	if err := json.Unmarshal([]byte(`{"@type": 5}`), &e); err == nil {
		t.Fatal("expected an error for a non-string @type")
	}
}
