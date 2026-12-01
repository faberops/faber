package memory_test

import (
	"strings"
	"testing"

	"github.com/faberops/faber/internal/operator/memory"
)

func TestRedactPIIAndSecrets(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		input     string
		wantSub   []string
		forbidSub []string
		wantCount int
	}{
		{
			name:      "emails redacted",
			input:     "Alert assigned to alice.ops+prod@example.org and bob@corp.eu",
			wantSub:   []string{memory.RedactedEmail},
			forbidSub: []string{"alice.ops+prod@example.org", "bob@corp.eu"},
			wantCount: 2,
		},
		{
			name:      "ipv4 addresses redacted",
			input:     "Pod crash on node 10.244.1.18 connecting to 192.168.10.42:5432",
			wantSub:   []string{memory.RedactedIPv4, ":5432"},
			forbidSub: []string{"10.244.1.18", "192.168.10.42"},
			wantCount: 2,
		},
		{
			name:      "ipv6 full compressed bracketed and mapped redacted",
			input:     "Ingress peer 2001:0db8:85a3:0000:0000:8a2e:0370:7334 and [2001:db8::1]:8443 and fe80::1 and ::ffff:192.0.2.128",
			wantSub:   []string{memory.RedactedIPv6, "[" + memory.RedactedIPv6 + "]:8443"},
			forbidSub: []string{"2001:0db8:85a3", "2001:db8::1", "fe80::1", "192.0.2.128"},
			wantCount: 4,
		},
		{
			name:      "jwt token redacted",
			input:     "Saw token eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiIxMjM0NTY3ODkwIiwibmFtZSI6IkphbiJ9.SflKxwRJSMeKKF2QT4fwpMeJf36POk6yJV_adQssw5c in stderr",
			wantSub:   []string{memory.RedactedJWT},
			forbidSub: []string{"eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9", "SflKxwRJSMeKKF2QT4fwpMeJf36POk6yJV_adQssw5c"},
			wantCount: 1,
		},
		{
			name:      "bearer and basic authorization headers redacted",
			input:     "Authorization: Bearer abcdef1234567890xyz and Authorization: Basic dXNlcjpwYXNzMTIzNA==",
			wantSub:   []string{"Bearer " + memory.RedactedToken, "Basic " + memory.RedactedToken},
			forbidSub: []string{"abcdef1234567890xyz", "dXNlcjpwYXNzMTIzNA=="},
			wantCount: 2,
		},
		{
			name:      "provider api keys redacted",
			input:     "Leaked ghp_1234567890abcdefghij1234567890abcd and sk-proj-abcdefghijklmnop123456 and AKIAIOSFODNN7EXAMPLE and xoxb-1234567890-abcdef",
			wantSub:   []string{memory.RedactedAPIKey},
			forbidSub: []string{"ghp_1234567890", "sk-proj-abcdefgh", "AKIAIOSFODNN7EXAMPLE", "xoxb-1234567890"},
			wantCount: 4,
		},
		{
			name:      "passwords and dsn credentials redacted",
			input:     "postgres://faber:s3cr3tPass@db.internal:5432/faber password=mySuperPassword123 api_key=\"tok_9876543210\"",
			wantSub:   []string{"postgres://faber:" + memory.RedactedPassword + "@db.internal:5432/faber", "password=" + memory.RedactedPassword, `api_key="` + memory.RedactedSecret + `"`},
			forbidSub: []string{"s3cr3tPass", "mySuperPassword123", "tok_9876543210"},
			wantCount: 3,
		},
		{
			name:      "pem private key redacted",
			input:     "key:\n-----BEGIN RSA PRIVATE KEY-----\nMIIEowIBAAKCAQEAtest\n-----END RSA PRIVATE KEY-----\ndone",
			wantSub:   []string{memory.RedactedPrivateKey},
			forbidSub: []string{"MIIEowIBAAKCAQEAtest"},
			wantCount: 1,
		},
		{
			name:      "clean operational text untouched",
			input:     "Deployment selfhosted/flaresolverr OOMKilled at 12:34:56 with image tag v3.3.21 in kubernetes/apps/selfhosted/flaresolverr/helmrelease.yaml",
			wantSub:   []string{"12:34:56", "v3.3.21", "selfhosted/flaresolverr"},
			forbidSub: []string{"REDACTED"},
			wantCount: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, count := memory.Redact(tc.input)
			if count != tc.wantCount {
				t.Errorf("Redact count = %d, want %d (got=%q)", count, tc.wantCount, got)
			}
			for _, sub := range tc.wantSub {
				if !strings.Contains(got, sub) {
					t.Errorf("Redact output missing expected substring %q in %q", sub, got)
				}
			}
			for _, bad := range tc.forbidSub {
				if strings.Contains(got, bad) {
					t.Errorf("Redact output leaked forbidden substring %q in %q", bad, got)
				}
			}
		})
	}
}
