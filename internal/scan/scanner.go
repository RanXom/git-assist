// Package scan redacts secrets from diff payloads and check logs before they
// are persisted, displayed or sent to the local LLM, and flags changes to
// protected paths (.env, private keys, credential files).
package scan

import (
	"fmt"
	"math"
	"path"
	"regexp"
	"sort"
	"strings"

	"git-assist/internal/schema"
)

// Result is the outcome of scanning a diff payload.
type Result struct {
	Payload        *schema.DiffPayload // copy with redacted patches
	SecretsFound   int                 // number of redacted spans
	RedactedPaths  []string            // secret-redacted OR protected paths
	ProtectedPaths []string
	BlockedReasons []string
}

// BlockedReason joins the blocking reasons, or returns nil when clean.
func (r Result) BlockedReason() *string {
	if len(r.BlockedReasons) == 0 {
		return nil
	}
	s := strings.Join(r.BlockedReasons, "; ")
	return &s
}

// ---------------------------------------------------------------------------
// High-confidence secret patterns (applied to the whole patch text)
// ---------------------------------------------------------------------------

type textRule struct {
	name string
	re   *regexp.Regexp
	repl string
}

var textRules = []textRule{
	{
		name: "private-key",
		re:   regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----.*?(?:-----END [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----|\z)`),
		repl: "[REDACTED:private-key]",
	},
	{
		name: "github-token",
		re:   regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9]{36,}|github_pat_[A-Za-z0-9_]{22,})\b`),
		repl: "[REDACTED:github-token]",
	},
	{
		name: "aws-access-key",
		re:   regexp.MustCompile(`\b(?:AKIA|ASIA|AGPA|AIDA|AROA|AIPA|ANPA|ANVA)[0-9A-Z]{16}\b`),
		repl: "[REDACTED:aws-access-key]",
	},
	{
		name: "google-api-key",
		re:   regexp.MustCompile(`\bAIza[0-9A-Za-z_\-]{35}\b`),
		repl: "[REDACTED:google-api-key]",
	},
	{
		name: "api-key",
		re:   regexp.MustCompile(`\bsk-(?:proj-|ant-|live-|test-)?[A-Za-z0-9_\-]{20,}\b`),
		repl: "[REDACTED:api-key]",
	},
	{
		name: "slack-token",
		re:   regexp.MustCompile(`\bxox[baprs]-[0-9A-Za-z\-]{10,}\b`),
		repl: "[REDACTED:slack-token]",
	},
	{
		name: "npm-token",
		re:   regexp.MustCompile(`\bnpm_[A-Za-z0-9]{36}\b`),
		repl: "[REDACTED:npm-token]",
	},
	{
		name: "jwt",
		re:   regexp.MustCompile(`\beyJ[A-Za-z0-9_\-]{8,}\.[A-Za-z0-9_\-]{8,}\.[A-Za-z0-9_\-]{8,}\b`),
		repl: "[REDACTED:jwt]",
	},
	{
		name: "url-password",
		re:   regexp.MustCompile(`\b([a-z][a-z0-9+.\-]*://[^/\s:@]+:)([^/\s@]+)(@)`),
		repl: "${1}[REDACTED:url-password]${3}",
	},
}

// ---------------------------------------------------------------------------
// Generic assignment rules (key = "quoted literal")
// ---------------------------------------------------------------------------

var (
	secretKeyRe = regexp.MustCompile(`(?i)^(?:[a-z0-9]+[_-])*(?:password|passwd|pwd|secret|api[_-]?key|apikey|access[_-]?token|auth[_-]?token|refresh[_-]?token|client[_-]?secret|private[_-]?key|secret[_-]?key|token|credentials?)$`)
	assignRe    = regexp.MustCompile(`\b([A-Za-z_][A-Za-z0-9_]*)\s*[:=]\s*(["'])([^"'\n]{8,})(["'])`)
	// Values that are obviously placeholders or template references.
	placeholderRe = regexp.MustCompile(`(?i)^(?:changeme|change-me|example.*|your[_-].*|x{3,}.*|\*{3,}.*|<.*>|\$\{?.*|\{\{.*|placeholder.*|dummy.*|none|null|true|false|todo|redacted.*)$`)
)

// ---------------------------------------------------------------------------
// High-entropy token detection
// ---------------------------------------------------------------------------

var entropyTokenRe = regexp.MustCompile(`[A-Za-z0-9+/=_\-]{24,}`)

const entropyThreshold = 4.5

// ---------------------------------------------------------------------------
// Public API
// ---------------------------------------------------------------------------

// Scan returns a copy of p with every reviewable file patch redacted.
func Scan(p *schema.DiffPayload) Result {
	out := &schema.DiffPayload{
		Repo:      p.Repo,
		Branch:    p.Branch,
		BaseRef:   p.BaseRef,
		HeadSHA:   p.HeadSHA,
		Truncated: p.Truncated,
		Files:     make([]schema.DiffFile, len(p.Files)),
	}
	res := Result{Payload: out}
	secretPaths := map[string]bool{}
	protectedPaths := map[string]bool{}

	for i, f := range p.Files {
		redacted, count := redactPatch(f.Patch)
		nf := f
		nf.Patch = redacted
		out.Files[i] = nf

		res.SecretsFound += count
		if count > 0 {
			secretPaths[f.Path] = true
		}
		if IsProtectedPath(f.Path) {
			protectedPaths[f.Path] = true
		}
	}

	flagged := map[string]bool{}
	for k := range secretPaths {
		flagged[k] = true
	}
	for k := range protectedPaths {
		flagged[k] = true
	}
	res.RedactedPaths = sortedKeys(flagged)
	res.ProtectedPaths = sortedKeys(protectedPaths)

	if res.SecretsFound > 0 {
		res.BlockedReasons = append(res.BlockedReasons,
			fmt.Sprintf("secrets detected and redacted (%d) in: %s", res.SecretsFound, strings.Join(sortedKeys(secretPaths), ", ")))
	}
	if len(res.ProtectedPaths) > 0 {
		res.BlockedReasons = append(res.BlockedReasons,
			"protected path changed: "+strings.Join(res.ProtectedPaths, ", "))
	}
	return res
}

// RedactText redacts secrets from arbitrary text (e.g. check logs) and
// returns the redacted text plus the number of redacted spans.
func RedactText(s string) (string, int) {
	out, count, _ := applyTextRules(s)
	out, n := redactLines(out)
	return out, count + n
}

// redactPatch redacts one file patch and reports how many spans were replaced.
func redactPatch(patch string) (string, int) {
	out, count, _ := applyTextRules(patch)
	out, n := redactLines(out)
	return out, count + n
}

func applyTextRules(s string) (string, int, []string) {
	total := 0
	var hit []string
	for _, r := range textRules {
		if strings.Contains(r.repl, "$") {
			n := len(r.re.FindAllStringIndex(s, -1))
			if n == 0 {
				continue
			}
			s = r.re.ReplaceAllString(s, r.repl)
			total += n
			hit = append(hit, r.name)
			continue
		}
		n := 0
		s = r.re.ReplaceAllStringFunc(s, func(string) string {
			n++
			return r.repl
		})
		if n > 0 {
			total += n
			hit = append(hit, r.name)
		}
	}
	return s, total, hit
}

func redactLines(s string) (string, int) {
	lines := strings.Split(s, "\n")
	total := 0
	for i, line := range lines {
		line, ng := redactAssignments(line)
		line, ne := redactEntropy(line)
		if ng+ne > 0 {
			total += ng + ne
			lines[i] = line
		}
	}
	return strings.Join(lines, "\n"), total
}

func redactAssignments(line string) (string, int) {
	matches := assignRe.FindAllStringSubmatchIndex(line, -1)
	if len(matches) == 0 {
		return line, 0
	}
	var b strings.Builder
	last := 0
	count := 0
	for _, m := range matches {
		// groups: 1 key, 2 open quote, 3 value, 4 close quote (byte indices relative to line)
		key := line[m[2]:m[3]]
		openQ := line[m[4]:m[5]]
		valStart, valEnd := m[6], m[7]
		closeQ := line[m[8]:m[9]]
		value := line[valStart:valEnd]
		if openQ != closeQ || !secretKeyRe.MatchString(key) {
			continue
		}
		if strings.HasPrefix(value, "[REDACTED") || placeholderRe.MatchString(value) {
			continue
		}
		b.WriteString(line[last:valStart])
		b.WriteString("[REDACTED:generic-secret]")
		b.WriteString(line[valEnd : valEnd+1]) // closing quote
		last = valEnd + 1
		count++
	}
	if count == 0 {
		return line, 0
	}
	b.WriteString(line[last:])
	return b.String(), count
}

func redactEntropy(line string) (string, int) {
	matches := entropyTokenRe.FindAllStringIndex(line, -1)
	if len(matches) == 0 {
		return line, 0
	}
	var b strings.Builder
	last := 0
	count := 0
	for _, m := range matches {
		tok := line[m[0]:m[1]]
		if strings.HasPrefix(tok, "REDACTED") || !looksRandom(tok) {
			continue
		}
		b.WriteString(line[last:m[0]])
		b.WriteString("[REDACTED:high-entropy]")
		last = m[1]
		count++
	}
	if count == 0 {
		return line, 0
	}
	b.WriteString(line[last:])
	return b.String(), count
}

// looksRandom reports whether tok looks like a generated secret rather than a
// hash, identifier or path.
func looksRandom(tok string) bool {
	if len(tok) < 24 {
		return false
	}
	var hasUpper, hasLower, hasDigit, hasSymbol bool
	hexOnly := true
	for _, r := range tok {
		switch {
		case r >= 'A' && r <= 'F', r >= 'a' && r <= 'f', r >= '0' && r <= '9':
		default:
			hexOnly = false
		}
		switch {
		case r >= 'A' && r <= 'Z':
			hasUpper = true
		case r >= 'a' && r <= 'z':
			hasLower = true
		case r >= '0' && r <= '9':
			hasDigit = true
		default:
			hasSymbol = true
		}
	}
	if hexOnly {
		return false // git SHAs, md5/sha digests, UUIDs without dashes
	}
	hasLetter := hasUpper || hasLower
	if !hasLetter {
		return false
	}
	// Require a digit, or a mixed-case token containing a symbol such as + / = _ -.
	if !hasDigit && !(hasUpper && hasLower && hasSymbol) {
		return false
	}
	return shannon(tok) >= entropyThreshold
}

func shannon(s string) float64 {
	counts := make(map[rune]int)
	n := 0
	for _, r := range s {
		counts[r]++
		n++
	}
	if n == 0 {
		return 0
	}
	var e float64
	for _, c := range counts {
		p := float64(c) / float64(n)
		e -= p * math.Log2(p)
	}
	return e
}

// IsProtectedPath reports whether path is a sensitive file that should never
// be committed without explicit human override.
func IsProtectedPath(p string) bool {
	base := strings.ToLower(path.Base(strings.ReplaceAll(p, "\\", "/")))
	if base == ".env" {
		return true
	}
	if strings.HasPrefix(base, ".env.") {
		switch strings.TrimPrefix(base, ".env.") {
		case "example", "sample", "template", "dist", "defaults":
			return false
		}
		return true
	}
	switch base {
	case "id_rsa", "id_dsa", "id_ecdsa", "id_ed25519",
		".netrc", ".npmrc", ".pypirc", ".htpasswd", ".git-credentials",
		"credentials", "credentials.json", "service-account.json":
		return true
	}
	for _, ext := range []string{".pem", ".key", ".p12", ".pfx", ".jks", ".keystore", ".ppk", ".kdbx", ".ovpn"} {
		if strings.HasSuffix(base, ext) {
			return true
		}
	}
	lp := strings.ToLower(strings.ReplaceAll(p, "\\", "/"))
	if strings.Contains(lp, ".aws/credentials") || strings.Contains(lp, ".ssh/id_") {
		return true
	}
	return false
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
