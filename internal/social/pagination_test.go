package social

import (
	"encoding/base64"
	"encoding/json"
	"testing"
)

func TestEmptySocialPagesSerializeAsArrays(t *testing.T) {
	end, err := json.Marshal(socialListCursor{Scope: "test", Offset: 1})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		values []string
		cursor string
	}{
		{name: "nil input"},
		{name: "empty input", values: []string{}},
		{name: "exhausted cursor", values: []string{"first"}, cursor: base64.RawURLEncoding.EncodeToString(end)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			items, next, err := paginateSocial(tc.values, tc.cursor, 20, "test")
			if err != nil || next != "" {
				t.Fatalf("empty page: next=%q err=%v", next, err)
			}
			payload, err := json.Marshal(struct {
				Items []string `json:"items"`
			}{Items: items})
			if err != nil || string(payload) != `{"items":[]}` {
				t.Fatalf("array contract: %s err=%v", payload, err)
			}
		})
	}
}
