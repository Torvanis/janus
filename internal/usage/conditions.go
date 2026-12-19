package usage

import (
	"fmt"
	"sort"
	"strings"
)

// Billing conditions an administrator sets on an upstream or a model: how
// that account is billed when the provider's response cannot say so (a
// Spot endpoint, a Private Inference account, a US-only region). They are
// matched by price lines and catalog modifiers that name them, exactly like
// a tier or location the response reports (which wins when both are set).

// CleanBillingConditions validates administrator-set billing conditions:
// names must be tier or geo (ModifierConditions) and values must have a line
// condition's form (lower-case letters, digits, '.', '_', '-'; up to 32).
// Values are trimmed and lower-cased; an empty value removes the condition.
// The result is nil when nothing is set.
func CleanBillingConditions(in map[string]string) (map[string]string, error) {
	var out map[string]string
	for name, v := range in {
		name = strings.ToLower(strings.TrimSpace(name))
		if !ModifierConditions[name] {
			return nil, fmt.Errorf("unknown billing condition %q (use tier or geo)", name)
		}
		v = strings.ToLower(strings.TrimSpace(v))
		if v == "" {
			continue
		}
		if !conditionValue.MatchString(v) {
			return nil, fmt.Errorf("%s %q: use lower-case letters, digits, '.', '_' or '-' (up to 32 characters)", name, v)
		}
		if out == nil {
			out = map[string]string{}
		}
		out[name] = v
	}
	return out, nil
}

// FormatConditions writes conditions the way a line key does
// ("geo=us,tier=private", names in alphabetical order); "" when empty.
func FormatConditions(c map[string]string) string {
	if len(c) == 0 {
		return ""
	}
	names := make([]string, 0, len(c))
	for k := range c {
		names = append(names, k)
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names))
	for _, k := range names {
		parts = append(parts, k+"="+c[k])
	}
	return strings.Join(parts, ",")
}

// ParseConditions reads FormatConditions' form back; malformed parts are
// skipped (the stored value was validated when it was written).
func ParseConditions(s string) map[string]string {
	var out map[string]string
	for _, part := range strings.Split(s, ",") {
		name, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok || name == "" || v == "" {
			continue
		}
		if out == nil {
			out = map[string]string{}
		}
		out[name] = v
	}
	return out
}
