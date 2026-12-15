package config

import (
	"strings"
	"testing"
)

func TestAuditStreamsAndBackupConfig(t *testing.T) {
	base := "sandbox:\n  mode: local\n"
	ok := []string{
		"audit:\n  streams:\n    - name: siem\n      url: https://siem.example.com/in\n      token_env: SIEM_TOKEN\n",
		"audit:\n  streams:\n    - name: hec\n      url: https://splunk.example.com:8088/services/collector\n      format: splunk\n      token_env: HEC\n      token_prefix: Splunk\n",
		"audit:\n  streams:\n    - {name: local, url: \"http://127.0.0.1:9000/x\"}\n",
		"audit:\n  streams:\n    - {name: sys, type: syslog, address: \"logs.example.com:6514\", facility: authpriv}\n",
		"audit:\n  streams:\n    - {name: f, type: file, path: /var/log/harness/audit.jsonl}\n    - {name: out, type: stdout}\n",
		"backup:\n  key_env: BK\n  dir: /var/backups/harness\n  schedule: \"0 3 * * *\"\n  keep_last: 7\n",
		"backup:\n  key_env: BK\n  s3: {bucket: my-backups, prefix: prod, access_key_env: AK, secret_key_env: SK}\n",
		"backup:\n  key_env: BK\n  s3: {bucket: b-1, endpoint: \"http://localhost:9000\", path_style: true, access_key_env: AK, secret_key_env: SK}\n",
	}
	for _, y := range ok {
		if _, err := Parse([]byte(base + y)); err != nil {
			t.Errorf("%s: %v", y, err)
		}
	}
	c, _ := Parse([]byte(base + ok[0]))
	if s := c.Audit.Streams[0]; s.Type != "webhook" || s.Format != "json" || s.TokenHeader != "Authorization" || s.TokenPrefix != "Bearer" || s.BatchSize != 100 {
		t.Fatalf("defaults: %+v", s)
	}
	c, _ = Parse([]byte(base + ok[6]))
	if c.Backup.S3.Region != "us-east-1" {
		t.Fatalf("region default: %q", c.Backup.S3.Region)
	}

	bad := map[string]string{
		"audit:\n  streams:\n    - {name: Bad Name, url: \"https://x.example.com\"}\n":                               "name",
		"audit:\n  streams:\n    - {name: a, url: \"https://x.example.com\"}\n    - {name: a, type: stdout}\n":       "used twice",
		"audit:\n  streams:\n    - {name: a, url: \"http://siem.example.com/in\"}\n":                                 "https",
		"audit:\n  streams:\n    - {name: a, url: \"https://u:p@siem.example.com/in\"}\n":                            "without credentials",
		"audit:\n  streams:\n    - {name: a, url: \"https://x.example.com\", token_env: \"abc def\"}\n":              "not hold the secret",
		"audit:\n  streams:\n    - {name: a, url: \"https://x.example.com\", format: xml}\n":                         "format",
		"audit:\n  streams:\n    - {name: a, url: \"https://x.example.com\", token_header: \"X: y\"}\n":              "token_header",
		"audit:\n  streams:\n    - {name: a, type: syslog, address: \"logs.example.com:514\", insecure_tcp: true}\n": "loopback",
		"audit:\n  streams:\n    - {name: a, type: syslog, address: \"logs.example.com:6514\", facility: nope}\n":    "facility",
		"audit:\n  streams:\n    - {name: a, type: file, path: audit.jsonl}\n":                                       "absolute",
		"audit:\n  streams:\n    - {name: a, type: kafka}\n":                                                         "type",
		"audit:\n  streams:\n    - {name: a, type: stdout, cert_file: /c}\n":                                         "both cert_file",
		"backup:\n  dir: /var/backups\n":                                                                                           "key_env",
		"backup:\n  key_env: BK\n":                                                                                                 "exactly one",
		"backup:\n  key_env: BK\n  dir: relative\n":                                                                                "absolute",
		"encryption:\n  key_env: DK\nbackup:\n  key_env: DK\n  dir: /b\n":                                                          "its own key",
		"backup:\n  key_env: BK\n  dir: /b\n  s3: {bucket: bb-b, access_key_env: A, secret_key_env: S}\n":                          "exactly one",
		"backup:\n  key_env: BK\n  s3: {bucket: Bad_Bucket, access_key_env: A, secret_key_env: S}\n":                               "bucket",
		"backup:\n  key_env: BK\n  s3: {bucket: bbb, access_key_env: A}\n":                                                         "secret_key_env",
		"backup:\n  key_env: BK\n  s3: {bucket: bbb, endpoint: \"http://s3.example.com\", access_key_env: A, secret_key_env: S}\n": "https",
		"backup:\n  key_env: BK\n  dir: /b\n  keep_days: -1\n":                                                                     "negative",
	}
	for y, want := range bad {
		_, err := Parse([]byte(base + y))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: want %q, got %v", y, want, err)
		}
	}
}
