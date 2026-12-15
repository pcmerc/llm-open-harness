package backup

import (
	"strings"
	"testing"

	"github.com/pcmerc/llm-open-harness/internal/config"
)

// Errors name the setting, never its value: a secret pasted into a *_env
// field by mistake must not reach the logs.
func TestErrorsDontEchoEnvValues(t *testing.T) {
	pasted := "BKSECRET" + "0123456789ABCDEF"
	if _, err := NewKeyring(config.Backup{KeyEnv: pasted}); err == nil || strings.Contains(err.Error(), pasted) {
		t.Errorf("keyring: %v", err)
	}
	t.Setenv("BK_TEST_KEY", "not-a-key")
	if _, err := NewKeyring(config.Backup{KeyEnv: "BK_TEST_KEY"}); err == nil || strings.Contains(err.Error(), "BK_TEST_KEY") || strings.Contains(err.Error(), "not-a-key") {
		t.Errorf("bad key: %v", err)
	}
	_, err := NewS3(config.BackupS3{Bucket: "b", Region: "us-east-1", AccessKeyEnv: pasted, SecretKeyEnv: pasted})
	if err == nil || strings.Contains(err.Error(), pasted) {
		t.Errorf("s3: %v", err)
	}
}
