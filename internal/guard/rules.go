package guard

import (
	"math"
	"regexp"
	"strings"
)

// rule is one built-in kind of secret. Rules are tried only when one of
// their keywords occurs in the text (case-insensitively), which keeps a scan
// of text without secrets cheap. group is the submatch that is the secret
// itself (0 = the whole match), so "password=…" keeps its key and loses only
// the value. check, when set, rejects matches that are not secrets, such as
// placeholders or code.
type rule struct {
	label    string
	keywords []string
	re       *regexp.Regexp
	group    int
	check    func(string) bool
}

// Rules are RE2 expressions: matching takes time linear in the text, so no
// input can make a scan slow. More specific rules come first; where matches
// overlap the earliest, then the longest, then the earlier rule wins.
var secretRules = []rule{
	{label: "private key", keywords: []string{"private key"},
		re: regexp.MustCompile(`-----BEGIN ([A-Z0-9]+ )*PRIVATE KEY( BLOCK)?-----(?:[\s\S]*?-----END ([A-Z0-9]+ )*PRIVATE KEY( BLOCK)?-----|[A-Za-z0-9+/=\s:,-]*)`)},
	{label: "AWS access key", keywords: []string{"akia", "asia", "abia", "acca"},
		re: regexp.MustCompile(`\b(?:AKIA|ASIA|ABIA|ACCA)[A-Z0-9]{16}\b`)},
	{label: "AWS secret key", keywords: []string{"secret"},
		re: regexp.MustCompile(`(?i)aws_?secret_?(?:access_?)?key["']?\s*[:=]\s*["']?([A-Za-z0-9/+=]{40})(?:[^A-Za-z0-9/+=]|$)`), group: 1},
	{label: "GitHub token", keywords: []string{"ghp_", "gho_", "ghu_", "ghs_", "ghr_", "github_pat_"},
		re: regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9]{36,251}|github_pat_[A-Za-z0-9_]{80,255})\b`)},
	{label: "GitLab token", keywords: []string{"glpat-", "gldt-", "glrt-"},
		re: regexp.MustCompile(`\bgl(?:pat|dt|rt)-[A-Za-z0-9_-]{20,}`)},
	{label: "Anthropic API key", keywords: []string{"sk-ant-"},
		re: regexp.MustCompile(`\bsk-ant-[A-Za-z0-9_-]{20,}`)},
	{label: "OpenAI API key", keywords: []string{"sk-"},
		re: regexp.MustCompile(`\bsk-(?:proj-|svcacct-|admin-)?[A-Za-z0-9_-]{20,}`)},
	{label: "Slack token", keywords: []string{"xox"},
		re: regexp.MustCompile(`\bxox[abposr]-[A-Za-z0-9-]{10,}`)},
	// This finds webhook addresses anywhere in text, so it is deliberately
	// unanchored: it never decides whether a URL may be fetched.
	{label: "Slack webhook", keywords: []string{"hooks.slack.com"},
		re: regexp.MustCompile(`\bhooks[.]slack[.]com/(?:services|workflows|triggers)/[A-Za-z0-9/_-]{20,}`)},
	{label: "Stripe key", keywords: []string{"_live_", "_test_"},
		re: regexp.MustCompile(`\b[sr]k_(?:live|test)_[A-Za-z0-9]{20,}`)},
	{label: "Google API key", keywords: []string{"aiza"},
		re: regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{35}\b`)},
	{label: "Google OAuth client secret", keywords: []string{"gocspx-"},
		re: regexp.MustCompile(`\bGOCSPX-[A-Za-z0-9_-]{28}`)},
	{label: "Hugging Face token", keywords: []string{"hf_"},
		re: regexp.MustCompile(`\bhf_[A-Za-z0-9]{34,}\b`)},
	{label: "npm token", keywords: []string{"npm_"},
		re: regexp.MustCompile(`\bnpm_[A-Za-z0-9]{36}\b`)},
	{label: "PyPI token", keywords: []string{"pypi-"},
		re: regexp.MustCompile(`\bpypi-AgEIcHlwaS5vcmc[A-Za-z0-9_-]{50,}`)},
	{label: "SendGrid key", keywords: []string{"sg."},
		re: regexp.MustCompile(`\bSG\.[A-Za-z0-9_-]{22}\.[A-Za-z0-9_-]{43}\b`)},
	{label: "DigitalOcean token", keywords: []string{"dop_v1_", "doo_v1_", "dor_v1_"},
		re: regexp.MustCompile(`\bdo[opr]_v1_[a-f0-9]{64}\b`)},
	{label: "Shopify token", keywords: []string{"shpat_", "shpss_", "shpca_", "shppa_"},
		re: regexp.MustCompile(`\bshp(?:at|ss|ca|pa)_[a-fA-F0-9]{32}\b`)},
	{label: "HashiCorp Vault token", keywords: []string{"hvs.", "hvb."},
		re: regexp.MustCompile(`\bhv[sb]\.[A-Za-z0-9_-]{24,}`)},
	{label: "Databricks token", keywords: []string{"dapi"},
		re: regexp.MustCompile(`\bdapi[a-f0-9]{32}(?:-\d)?\b`)},
	{label: "Telegram bot token", keywords: []string{":aa"},
		re: regexp.MustCompile(`\b\d{8,10}:AA[A-Za-z0-9_-]{33}\b`)},
	{label: "harness API key", keywords: []string{"olh_"},
		re: regexp.MustCompile(`\bolh_[ks]_[A-Za-z0-9_-]{40,}`)},
	{label: "JSON web token", keywords: []string{"eyj"},
		re: regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}`)},
	{label: "Azure storage key", keywords: []string{"accountkey="},
		re: regexp.MustCompile(`(?i)AccountKey=([A-Za-z0-9+/]{60,}={0,2})`), group: 1},
	{label: "password in a URL", keywords: []string{"://"},
		re: regexp.MustCompile(`\b[a-zA-Z][a-zA-Z0-9+.-]{1,20}://[^\s:/@"'<>]{1,256}:([^\s@/"'<>]{1,256})@`), group: 1, check: notPlaceholder},
	{label: "password", keywords: []string{"pass", "pwd", "secret", "token", "key"},
		re: regexp.MustCompile(`(?i)(?:password|passwd|pwd|passphrase|secret|secret_?key|api_?key|apikey|access_?token|auth_?token|client_?secret|private_?key)["']?\s*[:=]\s*["']?([^\s"'` + "`" + `,;]{8,256})`), group: 1, check: looksLikePassword},
}

// notPlaceholder rejects values that stand for a secret rather than being
// one: ${VAR}, <password>, %s, ****, "password".
func notPlaceholder(s string) bool {
	if s == "" || strings.ContainsAny(s[:1], "$<{%*[(") {
		return false
	}
	switch strings.ToLower(s) {
	case "password", "pass", "passwd", "secret", "changeme", "example", "xxxxxxxx", "redacted", "placeholder", "your-password", "yourpassword":
		return false
	}
	if strings.Count(s, s[:1]) == len(s) { // xxxxxxxx, ........
		return false
	}
	return true
}

// looksLikePassword keeps "key = value" matches whose value looks like a
// secret, not code (password = form.get(…), secret_key = settings.KEY) or
// prose. It needs two character classes, or a long, random-looking value.
func looksLikePassword(s string) bool {
	if !notPlaceholder(s) || strings.ContainsAny(s, "()[]{}") {
		return false
	}
	if isDottedIdent(s) || strings.HasSuffix(s, ":") {
		return false
	}
	var lower, upper, digit, other bool
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z':
			lower = true
		case r >= 'A' && r <= 'Z':
			upper = true
		case r >= '0' && r <= '9':
			digit = true
		default:
			other = true
		}
	}
	classes := 0
	for _, b := range []bool{lower, upper, digit, other} {
		if b {
			classes++
		}
	}
	if classes >= 2 && (digit || other) {
		return true
	}
	return len(s) >= 20 && entropy(s) >= 3.5
}

// isDottedIdent reports identifiers and paths like os.environ or
// config.API_KEY: code that names a secret rather than holding one.
func isDottedIdent(s string) bool {
	if !strings.Contains(s, ".") {
		return false
	}
	for _, part := range strings.Split(s, ".") {
		if part == "" {
			return false
		}
		for i, r := range part {
			ok := r == '_' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (i > 0 && r >= '0' && r <= '9')
			if !ok {
				return false
			}
		}
	}
	return true
}

// entropy is the Shannon entropy of s in bits per byte.
func entropy(s string) float64 {
	var n [256]int
	for i := 0; i < len(s); i++ {
		n[s[i]]++
	}
	h := 0.0
	for _, c := range n {
		if c > 0 {
			p := float64(c) / float64(len(s))
			h -= p * math.Log2(p)
		}
	}
	return h
}
