package doctor

import (
	"net/url"
	"regexp"
	"sort"
	"strings"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
)

const redactedMarker = "[REDACTED]"

var (
	reBearer      = regexp.MustCompile(`(?i)\bbearer\s+[A-Za-z0-9._~+/=-]{4,}`)
	reGitHubPat   = regexp.MustCompile(`\b(?:ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9_]{10,}\b|\bgithub_pat_[A-Za-z0-9_]{10,}\b`)
	reOpenAIKey   = regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{8,}\b`)
	rePasswordKV  = regexp.MustCompile(`(?i)\b(?:password|passwd|secret|token|api_key)\s*[:=]\s*[^\s,;"]+`)
	reURLUserInfo = regexp.MustCompile(`://[^/\s@]+:[^/\s@]+@`)
	rePEMBlock    = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]+-----[\s\S]*?-----END [A-Z0-9 ]+-----`)
)

// Redactor provides defense-in-depth scrubbing of allowed structured values and
// scheme://host extraction for webhook URLs. Per §5.1, doctor never outputs raw
// error strings or free-text fields in the first place.
type Redactor struct {
	secrets []string
}

// NewRedactor constructs a Redactor populated with known secrets from env and config.
func NewRedactor(cfg *config.Config, getenv func(string) string) *Redactor {
	r := &Redactor{}
	if getenv != nil {
		r.AddSecret(getenv("QUOTA_FLEET_TOKEN"))
		r.AddSecret(getenv("GEMINI_API_KEY"))
	}
	if cfg != nil {
		r.AddConfig(cfg, getenv)
	}
	return r
}

// AddConfig registers all known secret values from cfg.
func (r *Redactor) AddConfig(cfg *config.Config, getenv func(string) string) {
	if r == nil || cfg == nil {
		return
	}
	r.AddSecret(cfg.API.Token)
	for _, t := range cfg.API.Tokens {
		r.AddSecret(t.Token)
	}
	r.AddSecret(cfg.Evaluator.APIKey)
	if getenv != nil {
		if envName := cfg.Evaluator.EffectiveAPIKeyEnv(); envName != "" {
			r.AddSecret(getenv(envName))
		}
	}
	if wh := cfg.Notifier.EffectiveWebhookURL(); wh != "" {
		r.AddSecret(wh)
		if u, err := url.Parse(wh); err == nil {
			if u.User != nil {
				if p, ok := u.User.Password(); ok {
					r.AddSecret(p)
				}
			}
			if u.RawQuery != "" {
				r.AddSecret(u.RawQuery)
			}
		}
	}
	for _, h := range cfg.Hosts {
		if h.ProxyCommand != nil {
			r.AddSecret(*h.ProxyCommand)
		}
		for _, a := range h.Agents {
			for _, v := range a.Env {
				r.AddSecret(v)
			}
		}
	}
}

// AddSecret registers a secret value for exact replacement.
func (r *Redactor) AddSecret(val string) {
	if r == nil {
		return
	}
	val = strings.TrimSpace(val)
	if len(val) < 4 {
		return
	}
	for _, existing := range r.secrets {
		if existing == val {
			return
		}
	}
	r.secrets = append(r.secrets, val)
	sort.Slice(r.secrets, func(i, j int) bool {
		return len(r.secrets[i]) > len(r.secrets[j])
	})
}

// Redact scrubs any registered secrets or generic credential patterns from s.
func (r *Redactor) Redact(s string) string {
	if s == "" {
		return s
	}
	out := s
	if r != nil {
		for _, sec := range r.secrets {
			if strings.Contains(out, sec) {
				out = strings.ReplaceAll(out, sec, redactedMarker)
			}
		}
	}
	out = rePEMBlock.ReplaceAllString(out, redactedMarker)
	out = reURLUserInfo.ReplaceAllString(out, "://"+redactedMarker+"@")
	out = reBearer.ReplaceAllString(out, "Bearer "+redactedMarker)
	out = reGitHubPat.ReplaceAllString(out, redactedMarker)
	out = reOpenAIKey.ReplaceAllString(out, redactedMarker)
	out = rePasswordKV.ReplaceAllString(out, redactedMarker)
	return out
}

// RedactWebhookURL extracts only "scheme://host" from a valid http/https webhook URL,
// stripping userinfo, path, query, and fragment. Returns ("", false) on invalid URL.
func RedactWebhookURL(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", false
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", false
	}
	return strings.ToLower(u.Scheme) + "://" + u.Host, true
}

// RedactReport applies defense-in-depth redaction to all string fields in r.
func (r *Redactor) RedactReport(rep *Report) {
	if r == nil || rep == nil {
		return
	}
	for i := range rep.Checks {
		c := &rep.Checks[i]
		c.Target = r.Redact(c.Target)
		c.Message = r.Redact(c.Message)
		c.Hint = r.Redact(c.Hint)
		if c.Detail != nil {
			c.Detail = r.redactMap(c.Detail)
		}
	}
}

func (r *Redactor) redactMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = r.redactValue(v)
	}
	return out
}

func (r *Redactor) redactValue(v any) any {
	switch tv := v.(type) {
	case string:
		return r.Redact(tv)
	case []string:
		cp := make([]string, len(tv))
		for i, s := range tv {
			cp[i] = r.Redact(s)
		}
		return cp
	case []any:
		cp := make([]any, len(tv))
		for i, elem := range tv {
			cp[i] = r.redactValue(elem)
		}
		return cp
	case map[string]any:
		return r.redactMap(tv)
	case []map[string]any:
		cp := make([]map[string]any, len(tv))
		for i, elem := range tv {
			cp[i] = r.redactMap(elem)
		}
		return cp
	default:
		return v
	}
}
