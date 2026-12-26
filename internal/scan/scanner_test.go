package scan

import (
	"strings"
	"testing"

	"git-assist/internal/schema"
)

func TestRedactTextHighConfidencePatterns(t *testing.T) {
	ghToken := "ghp_" + strings.Repeat("A1b2C3d4E5", 4)
	ghFine := "github_pat_" + strings.Repeat("aB3_", 6)
	awsKey := "AKIAIOSFODNN7EXAMPLE"
	googleKey := "AIza" + strings.Repeat("aB3", 12)[:35]
	skKey := "sk-proj-" + strings.Repeat("aB3dE5", 5)
	slack := "xoxb-" + "1234567890-abcdefghij"
	npm := "npm_" + strings.Repeat("aB3dE5", 6)
	jwt := "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.dozjgNryP4J3jVmNHl0w5N_XgL0n3I9PlFUP0THsR8U"
	priv := "-----BEGIN RSA PRIVATE KEY-----\nMIIEowIBAAKCAQEA1234567890abcdef\n-----END RSA PRIVATE KEY-----"
	entropy := "q9Xk2mPz7Lr4Tv8Wn3Bc6Yh1Jd5Fs0Ga"

	cases := []struct {
		name        string
		in          string
		wantContain string
		wantAbsent  string
		minCount    int
	}{
		{"github classic", "GITHUB_TOKEN=" + ghToken + "\n", "[REDACTED:github-token]", "A1b2C3d4E5", 1},
		{"github fine-grained", "tok " + ghFine + " end", "[REDACTED:github-token]", "aB3_aB3", 1},
		{"aws access key", "aws " + awsKey + " x", "[REDACTED:aws-access-key]", awsKey, 1},
		{"google api key", "key=" + googleKey + ";", "[REDACTED:google-api-key]", googleKey, 1},
		{"sk api key", "export OPENAI=" + skKey, "[REDACTED:api-key]", "aB3dE5aB3dE5", 1},
		{"slack token", "slack " + slack + " ok", "[REDACTED:slack-token]", slack, 1},
		{"npm token", "//registry/:_authToken=" + npm, "[REDACTED:npm-token]", npm, 1},
		{"jwt", "Authorization: Bearer " + jwt, "[REDACTED:jwt]", "dozjgNryP4J3", 1},
		{"private key block", "x\n" + priv + "\ny", "[REDACTED:private-key]", "MIIEowIBAAKCAQEA", 1},
		{"unterminated private key", "-----BEGIN OPENSSH PRIVATE KEY-----\nabc\n", "[REDACTED:private-key]", "abc", 1},
		{"url password", "postgres://admin:s3cr3tPass@db.internal:5432/app", "postgres://admin:[REDACTED:url-password]@db.internal:5432/app", "s3cr3tPass", 1},
		{"generic quoted assignment", `password = "hunter2hunter2"`, `password = "[REDACTED:generic-secret]"`, "hunter2hunter2", 1},
		{"generic env-style", `API_KEY="live_9f8e7d6c5b4a3210fedcba9876543210"`, "API_KEY=\"[REDACTED:generic-secret]\"", "live_9f8e", 1},
		{"generic colon yaml", `client_secret: "top-secret-value-1"`, "[REDACTED:generic-secret]", "top-secret-value", 1},
		{"high entropy token", "blob: " + entropy + " end", "[REDACTED:high-entropy]", entropy, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, n := RedactText(tc.in)
			if n < tc.minCount {
				t.Errorf("redactions = %d, want >= %d (got %q)", n, tc.minCount, got)
			}
			if !strings.Contains(got, tc.wantContain) {
				t.Errorf("redacted text missing %q: %q", tc.wantContain, got)
			}
			if tc.wantAbsent != "" && strings.Contains(got, tc.wantAbsent) {
				t.Errorf("redacted text still contains secret fragment %q: %q", tc.wantAbsent, got)
			}
		})
	}
}

func TestRedactTextNoFalsePositives(t *testing.T) {
	cases := []struct {
		name string
		in   string
	}{
		{"git sha", "commit 0123456789abcdef0123456789abcdef01234567"},
		{"sha256 hex", "sha256: 9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08"},
		{"uuid", "id=550e8400-e29b-41d4-a716-446655440000"},
		{"long identifier", "func getRepositoryByOrganizationIdentifierForUser() {}"},
		{"placeholder changeme", `password = "changeme"`},
		{"placeholder your_", `api_key = "your_api_key_here"`},
		{"template var", `password = "${DB_PASSWORD}"`},
		{"angle placeholder", `password = "<redacted>"`},
		{"code getenv", `api_key = os.Getenv("API_KEY")`},
		{"go struct field without literal", `token := s.tokenStore.Load(ctx, id)`},
		{"empty diff line", "+"},
		{"ordinary sentence", "The session token is refreshed before the cookie expires."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, n := RedactText(tc.in)
			if n != 0 {
				t.Errorf("unexpected redaction (%d): input %q -> %q", n, tc.in, got)
			}
			if got != tc.in {
				t.Errorf("text changed: %q -> %q", tc.in, got)
			}
		})
	}
}

func TestRedactTextKeepsNonSecretLogLines(t *testing.T) {
	in := "ok  \tgit-assist/internal/scan\t0.01s\nFAIL\tgithub.com/demo/pkg [build failed]\n# github.com/demo/pkg\nsrc/x.go:10:2: undefined: Foo\n"
	got, n := RedactText(in)
	if n != 0 || got != in {
		t.Fatalf("log line redacted unexpectedly (n=%d): %q", n, got)
	}
}

func TestScanPayload(t *testing.T) {
	ghToken := "ghp_" + strings.Repeat("Z9y8X7w6V5", 4)
	raw := &schema.DiffPayload{
		Repo:    "local/demo",
		Branch:  "main",
		BaseRef: "HEAD",
		HeadSHA: "abc1234",
		Files: []schema.DiffFile{
			{
				Path:      "src/config.go",
				Status:    "M",
				Additions: 2,
				Patch:     "@@ -1,2 +1,3 @@\n package config\n+const token = \"" + ghToken + "\"\n+const sha = \"0123456789abcdef0123456789abcdef01234567\"\n",
			},
			{
				Path:      ".env",
				Status:    "A",
				Additions: 1,
				Patch:     "@@ -0,0 +1 @@\n+API_KEY=\"live_9f8e7d6c5b4a3210fedcba9876543210\"\n",
			},
			{
				Path:      ".env.example",
				Status:    "A",
				Additions: 1,
				Patch:     "@@ -0,0 +1 @@\n+API_KEY=your_api_key_here\n",
			},
			{
				Path:      "README.md",
				Status:    "M",
				Additions: 1,
				Patch:     "@@ -1 +1,2 @@\n hello\n+world\n",
			},
		},
	}

	res := Scan(raw)

	if res.SecretsFound < 2 {
		t.Fatalf("SecretsFound = %d, want >= 2", res.SecretsFound)
	}
	// Original payload must not be mutated (defensive copy).
	if !strings.Contains(raw.Files[0].Patch, ghToken) {
		t.Fatal("Scan mutated the input payload")
	}
	redacted := res.Payload
	if redacted == raw {
		t.Fatal("Scan must return a copy")
	}
	if strings.Contains(redacted.Files[0].Patch, ghToken) {
		t.Error("github token survived in redacted payload")
	}
	if !strings.Contains(redacted.Files[0].Patch, "[REDACTED:github-token]") {
		t.Error("expected github-token placeholder")
	}
	if !strings.Contains(redacted.Files[0].Patch, "0123456789abcdef0123456789abcdef01234567") {
		t.Error("non-secret git sha should be preserved")
	}
	if strings.Contains(redacted.Files[1].Patch, "live_9f8e7d6c") {
		t.Error(".env secret survived in redacted payload")
	}
	if strings.Contains(redacted.Files[2].Patch, "REDACTED") {
		t.Error(".env.example placeholder value should not be redacted")
	}
	if strings.Contains(redacted.Files[3].Patch, "REDACTED") {
		t.Error("README should be untouched")
	}

	if strings.Join(res.RedactedPaths, ",") != ".env,src/config.go" {
		t.Errorf("RedactedPaths = %v", res.RedactedPaths)
	}
	if strings.Join(res.ProtectedPaths, ",") != ".env" {
		t.Errorf("ProtectedPaths = %v", res.ProtectedPaths)
	}
	reason := res.BlockedReason()
	if reason == nil {
		t.Fatal("expected blocked reason for secrets/protected path")
	}
	if !strings.Contains(*reason, "secrets detected and redacted") {
		t.Errorf("reason missing secrets text: %q", *reason)
	}
	if !strings.Contains(*reason, "protected path changed: .env") {
		t.Errorf("reason missing protected path text: %q", *reason)
	}
	if strings.Contains(*reason, ".env.example") {
		t.Errorf("reason must not mention .env.example: %q", *reason)
	}
}

func TestScanCleanPayload(t *testing.T) {
	raw := &schema.DiffPayload{
		Repo: "local/demo", Branch: "main", BaseRef: "HEAD", HeadSHA: "abc1234",
		Files: []schema.DiffFile{{Path: "src/app.go", Status: "M", Additions: 1, Patch: "@@ -1 +1,2 @@\n a\n+b\n"}},
	}
	res := Scan(raw)
	if res.SecretsFound != 0 || res.BlockedReason() != nil || len(res.RedactedPaths) != 0 {
		t.Fatalf("clean payload flagged: %+v", res)
	}
	if res.Payload.Files[0].Patch != raw.Files[0].Patch {
		t.Error("clean patch changed")
	}
}

func TestScanProtectedPathWithoutSecret(t *testing.T) {
	raw := &schema.DiffPayload{
		Repo: "local/demo", Branch: "main", BaseRef: "HEAD", HeadSHA: "abc1234",
		Files: []schema.DiffFile{{Path: "deploy/server.pem", Status: "A", Additions: 1, Patch: "not matching any secret pattern\n"}},
	}
	res := Scan(raw)
	if res.SecretsFound != 0 {
		t.Fatalf("SecretsFound = %d, want 0", res.SecretsFound)
	}
	if len(res.ProtectedPaths) != 1 || res.ProtectedPaths[0] != "deploy/server.pem" {
		t.Fatalf("ProtectedPaths = %v", res.ProtectedPaths)
	}
	reason := res.BlockedReason()
	if reason == nil || !strings.Contains(*reason, "deploy/server.pem") {
		t.Fatalf("expected blocked reason for protected path, got %v", reason)
	}
}

func TestIsProtectedPath(t *testing.T) {
	protected := []string{
		".env", ".env.local", "app/.env.production", ".env.staging", "config/.env",
		"id_rsa", "keys/id_ed25519", ".ssh/id_ecdsa", ".aws/credentials",
		"certs/server.pem", "tls/private.key", "store.p12", "store.pfx", "app.jks",
		"secrets/credentials.json", "service-account.json", ".netrc", ".npmrc", ".htpasswd",
		"vpn/profile.ovpn", "vault.kdbx", ".git-credentials",
	}
	for _, p := range protected {
		if !IsProtectedPath(p) {
			t.Errorf("IsProtectedPath(%q) = false, want true", p)
		}
	}
	allowed := []string{
		".env.example", ".env.sample", ".env.template", ".env.dist", ".env.defaults",
		"src/app.py", "README.md", "internal/config/config.go", "docs/env.md",
		"tests/fixtures/sample_diff.json", "keyboard.go", "monkey.txt",
	}
	for _, p := range allowed {
		if IsProtectedPath(p) {
			t.Errorf("IsProtectedPath(%q) = true, want false", p)
		}
	}
}

func TestLooksRandom(t *testing.T) {
	random := []string{
		"q9Xk2mPz7Lr4Tv8Wn3Bc6Yh1Jd5Fs0Ga",
		"wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
		"aB3dE5fG7hI9jK1lM3nO5pQ7rS9tU1vW3xY5zA7b",
	}
	for _, tok := range random {
		if !looksRandom(tok) {
			t.Errorf("looksRandom(%q) = false, want true", tok)
		}
	}
	notRandom := []string{
		"short",
		"0123456789abcdef0123456789abcdef01234567", // hex digest
		"9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08",
		"getRepositoryByOrganizationIdentifierForUser",
		"internal/summarize/summarizer.go",
		"qwen2.5-coder-1.5b-instruct-q4_k_m.gguf",
		"ABCDEFGHIJKLMNOPQRSTUVWXYZABCD", // all upper, no digits
	}
	for _, tok := range notRandom {
		if looksRandom(tok) {
			t.Errorf("looksRandom(%q) = true, want false", tok)
		}
	}
}
