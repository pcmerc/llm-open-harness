package auth

import (
	"encoding/json"
	"slices"
	"testing"
)

func TestGroupsFromClaims(t *testing.T) {
	for _, tc := range []struct {
		claims, claim string
		want          []string
		unknown       bool
	}{
		{`{"groups":["a","b",3]}`, "", []string{"a", "b"}, false},
		{`{"roles":["x"]}`, "roles", []string{"x"}, false},
		{`{"email":"u@example.com"}`, "", nil, false},
		{`{"groups":"not-a-list"}`, "", nil, false},
		// Entra ID overage: the claim is replaced by a pointer.
		{`{"_claim_names":{"groups":"src1"},"_claim_sources":{"src1":{}}}`, "", nil, true},
		{`{"_claim_names":{"groups":"src1"}}`, "roles", nil, false},
	} {
		var all map[string]any
		if err := json.Unmarshal([]byte(tc.claims), &all); err != nil {
			t.Fatal(err)
		}
		got, unknown := groupsFromClaims(all, tc.claim)
		if !slices.Equal(got, tc.want) || unknown != tc.unknown {
			t.Errorf("%s: got %v %v", tc.claims, got, unknown)
		}
	}
}
