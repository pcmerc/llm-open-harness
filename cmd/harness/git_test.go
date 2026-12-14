package main

import (
	"reflect"
	"testing"
)

func TestParseRepo(t *testing.T) {
	for in, want := range map[string]map[string]string{
		"gh:acme/api":           {"host": "gh", "repo": "acme/api"},
		"gl:grp/sub/proj@dev":   {"host": "gl", "repo": "grp/sub/proj", "branch": "dev"},
		"gh:acme/api@feature/x": {"host": "gh", "repo": "acme/api", "branch": "feature/x"},
	} {
		got, err := parseRepo(in)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("parseRepo(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "acme/api", "gh:", ":acme/api", "gh:api"} {
		if _, err := parseRepo(bad); err == nil {
			t.Errorf("parseRepo(%q) succeeded", bad)
		}
	}
}
