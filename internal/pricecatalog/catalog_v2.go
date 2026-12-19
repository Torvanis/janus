package pricecatalog

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/torvanis/janus/internal/usage"
)

// Version 2 of the catalog format (FormatV2).
//
// Version 2 adds, beside everything version 1 has:
//
//   - token rates per modality, rate_{in|out|cached|cache_write_5m|cache_write_1h}_{text|audio|image|video}_nanousd,
//     and the conditions tier and geo on any token rate (with prompt_over,
//     any subset, in alphabetical order);
//   - the units price_item_nanousd (per generated item, condition kind),
//     price_audio_second_nanousd, price_ksearch_nanousd (per 1,000 searches)
//     and price_hour_nanousd, and the conditions geo, mode and kind on unit
//     lines;
//   - the model types music, realtime, ocr and search; any other lower-case
//     type on an entry is kept as a label;
//   - modifiers on entries and defaults: [{"when":{"tier":"private"},"multiply":1.4}].
//
// It is read leniently, so that a catalog published for a newer Janus
// never stops an older one from pricing what it does understand (owner
// rule: "If they don't recognize a price type in the gateway, just assume
// you need to be updated and move on"):
//
//   - unknown JSON fields anywhere are ignored;
//   - a price line this Janus cannot read (unknown unit, condition or
//     modality, or a value that is not a whole number), a modifier of an
//     unknown kind or with conditions it does not know, and a default for
//     an unknown type are skipped and counted in NotUnderstood;
//   - an entry whose prices were all skipped stays in the catalog with no
//     prices, so its model is unpriced (measured_unpriced), never $0, and
//     the provider's default does not stand in for it.
//
// What protects the catalog stays strict, exactly as in version 1: size,
// signature and key (manager), a higher version to apply, the format's
// major version, version, generated_at and publisher, provider names,
// sources, no negative price or multiplier, and no model listed twice.

// MaxNotUnderstoodSamples is how many skipped keys a catalog keeps as
// examples.
const MaxNotUnderstoodSamples = 20

// NotUnderstood is what a version 2 catalog holds that this Janus does not
// understand: how many prices (lines, modifiers, defaults) were skipped,
// and up to MaxNotUnderstoodSamples of them as "provider/model: key".
type NotUnderstood struct {
	Count   int      `json:"count"`
	Samples []string `json:"samples,omitempty"`
}

func (n *NotUnderstood) add(where, what string) {
	n.Count++
	if len(n.Samples) < MaxNotUnderstoodSamples {
		n.Samples = append(n.Samples, where+": "+what)
	}
}

var formatName = regexp.MustCompile(`^janus-price-catalog/([0-9]+)(\.[0-9]+)?$`)

// FormatMajor is the major version of a format name
// ("janus-price-catalog/2" and "janus-price-catalog/2.1" are 2), or 0 when
// it is not a catalog format.
func FormatMajor(format string) int {
	m := formatName.FindStringSubmatch(format)
	if m == nil {
		return 0
	}
	n, err := strconv.Atoi(m[1])
	if err != nil {
		return 0
	}
	return n
}

// FormatMajor is the catalog's format major version (1 or 2).
func (c *Catalog) FormatMajor() int { return FormatMajor(c.Format) }

var typeLabel = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,31}$`)

type rawCatalogV2 struct {
	Format      string            `json:"format"`
	Version     string            `json:"version"`
	GeneratedAt string            `json:"generated_at"`
	Publisher   string            `json:"publisher"`
	Entries     []json.RawMessage `json:"entries"`
	Defaults    []json.RawMessage `json:"defaults"`
}

type rawEntryV2 struct {
	Provider      string                     `json:"provider"`
	Model         string                     `json:"model"`
	Aliases       []string                   `json:"aliases"`
	Type          string                     `json:"type"`
	ContextWindow int64                      `json:"context_window"`
	Lines         map[string]json.RawMessage `json:"lines"`
	Source        Source                     `json:"source"`
	Note          string                     `json:"note"`
	Modifiers     []json.RawMessage          `json:"modifiers"`
}

func parseV2(raw []byte) (*Catalog, error) {
	var rc rawCatalogV2
	if err := json.Unmarshal(raw, &rc); err != nil {
		return nil, fmt.Errorf("read price catalog: %w", err)
	}
	if FormatMajor(rc.Format) != 2 {
		return nil, fmt.Errorf("price catalog format is %q, want %q", rc.Format, FormatV2)
	}
	c := &Catalog{Format: rc.Format, Version: rc.Version, GeneratedAt: rc.GeneratedAt, Publisher: rc.Publisher,
		Entries: []Entry{}, Defaults: []Default{}}
	if err := c.validateHeader(); err != nil {
		return nil, err
	}
	for i, msg := range rc.Entries {
		var re rawEntryV2
		if err := json.Unmarshal(msg, &re); err != nil {
			return nil, fmt.Errorf("price catalog entry %d: %w", i, err)
		}
		where := fmt.Sprintf("entry %s/%s", re.Provider, re.Model)
		if err := checkProvider(where, re.Provider); err != nil {
			return nil, err
		}
		if !typeLabel.MatchString(re.Type) {
			return nil, fmt.Errorf("%s: type %q must be a lower-case name", where, re.Type)
		}
		e := Entry{Provider: re.Provider, Model: re.Model, Aliases: re.Aliases, Type: re.Type, ContextWindow: re.ContextWindow,
			Source: re.Source, Note: re.Note}
		label := re.Provider + "/" + re.Model
		var err error
		if e.Lines, e.NotUnderstood, err = c.readLines(where, label, re.Lines); err != nil {
			return nil, err
		}
		mods, skipped, err := c.readModifiers(where, label, re.Modifiers)
		if err != nil {
			return nil, err
		}
		e.Modifiers, e.NotUnderstood = mods, e.NotUnderstood+skipped
		if err := checkSource(where, e.Source); err != nil {
			return nil, err
		}
		c.Entries = append(c.Entries, e)
	}
	for _, msg := range rc.Defaults {
		var re rawEntryV2
		if err := json.Unmarshal(msg, &re); err != nil {
			return nil, fmt.Errorf("price catalog default: %w", err)
		}
		where := fmt.Sprintf("default %s/%s", re.Provider, re.Type)
		if err := checkProvider(where, re.Provider); err != nil {
			return nil, err
		}
		label := re.Provider + " default " + re.Type
		if !validType(re.Type) {
			// A default for a type this Janus does not know can never
			// apply to one of its models.
			if err := checkNoNegative(where, re.Lines); err != nil {
				return nil, err
			}
			c.NotUnderstood.add(label, "type")
			continue
		}
		d := Default{Provider: re.Provider, Type: re.Type, Source: re.Source, Note: re.Note}
		var err error
		if d.Lines, d.NotUnderstood, err = c.readLines(where, label, re.Lines); err != nil {
			return nil, err
		}
		mods, skipped, err := c.readModifiers(where, label, re.Modifiers)
		if err != nil {
			return nil, err
		}
		d.Modifiers, d.NotUnderstood = mods, d.NotUnderstood+skipped
		if err := checkSource(where, d.Source); err != nil {
			return nil, err
		}
		c.Defaults = append(c.Defaults, d)
	}
	c.byModel = map[string]*Entry{}
	c.byDefault = map[string]*Default{}
	for i := range c.Entries {
		if err := c.addEntry(i, &c.Entries[i]); err != nil {
			return nil, err
		}
	}
	for i := range c.Defaults {
		if err := c.addDefault(&c.Defaults[i]); err != nil {
			return nil, err
		}
	}
	return c, nil
}

// readLines keeps the lines this Janus understands. A negative price is an
// error whether or not the line is understood.
func (c *Catalog) readLines(where, label string, raw map[string]json.RawMessage) (map[string]int64, int, error) {
	if len(raw) == 0 {
		return nil, 0, fmt.Errorf("%s has no prices", where)
	}
	if err := checkNoNegative(where, raw); err != nil {
		return nil, 0, err
	}
	keys := make([]string, 0, len(raw))
	for k := range raw {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	lines, skipped := map[string]int64{}, 0
	for _, k := range keys {
		v, ok := wholeNumber(raw[k])
		understood := ok
		if ok && !usage.IsTokenRate(k) {
			_, err := usage.ParseLine(k)
			understood = err == nil
		}
		if !understood {
			c.NotUnderstood.add(label, k)
			skipped++
			continue
		}
		lines[k] = v
	}
	return lines, skipped, nil
}

// checkNoNegative refuses a negative number under any key.
func checkNoNegative(where string, raw map[string]json.RawMessage) error {
	for k, msg := range raw {
		var f float64
		if json.Unmarshal(msg, &f) == nil && f < 0 {
			return fmt.Errorf("%s: %s must not be negative", where, k)
		}
	}
	return nil
}

// wholeNumber reads a JSON integer that fits in int64.
func wholeNumber(msg json.RawMessage) (int64, bool) {
	dec := json.NewDecoder(bytes.NewReader(msg))
	dec.UseNumber()
	var n json.Number
	if dec.Decode(&n) != nil {
		return 0, false
	}
	v, err := n.Int64()
	return v, err == nil
}

// readModifiers keeps the modifiers this Janus understands: kind multiply
// (the default) with conditions tier and/or geo. A multiplier that is not
// above zero is an error, like a negative price.
func (c *Catalog) readModifiers(where, label string, raw []json.RawMessage) ([]Modifier, int, error) {
	var out []Modifier
	skipped := 0
	// The reason is not part of the sample: samples name what was skipped
	// ("provider/model: modifiers[2]"), the same in every implementation.
	skip := func(i int, _ string) {
		c.NotUnderstood.add(label, fmt.Sprintf("modifiers[%d]", i))
		skipped++
	}
	for i, msg := range raw {
		var fields map[string]json.RawMessage
		if json.Unmarshal(msg, &fields) != nil {
			skip(i, "is not an object")
			continue
		}
		if k, ok := fields["kind"]; ok {
			var kind string
			if json.Unmarshal(k, &kind) != nil || kind != "multiply" {
				skip(i, "kind "+strings.TrimSpace(string(k)))
				continue
			}
		}
		mraw, ok := fields["multiply"]
		if !ok {
			skip(i, "has no multiply")
			continue
		}
		var mult float64
		if json.Unmarshal(mraw, &mult) != nil {
			skip(i, "multiply "+strings.TrimSpace(string(mraw)))
			continue
		}
		if !(mult > 0) || math.IsInf(mult, 0) {
			return nil, 0, fmt.Errorf("%s: modifiers[%d] multiply must be above zero", where, i)
		}
		var when map[string]string
		if json.Unmarshal(fields["when"], &when) != nil || len(when) == 0 {
			skip(i, "when "+strings.TrimSpace(string(fields["when"])))
			continue
		}
		known := true
		for name, v := range when {
			known = known && usage.ModifierConditions[name] && usage.ValidConditionValue(v)
		}
		if !known {
			skip(i, "when "+strings.TrimSpace(string(fields["when"])))
			continue
		}
		if len(out) == usage.MaxModifiers {
			skip(i, fmt.Sprintf("is more than %d modifiers", usage.MaxModifiers))
			continue
		}
		out = append(out, Modifier{When: when, Multiply: mult})
	}
	return out, skipped, nil
}

// withModifiers writes the modifiers out as lines (usage.ApplyModifiers):
// the entry's own, then the provider's for the entry's type where the
// entry has none for the same conditions.
func withModifiers(lines map[string]int64, own, provider []Modifier) map[string]int64 {
	if len(own) == 0 && len(provider) == 0 {
		return lines
	}
	seen := map[string]bool{}
	var mods []usage.Modifier
	for _, m := range own {
		seen[usage.Line{Conditions: m.When}.Key()] = true
		mods = append(mods, usage.Modifier{When: m.When, Multiply: m.Multiply})
	}
	for _, m := range provider {
		if !seen[usage.Line{Conditions: m.When}.Key()] {
			mods = append(mods, usage.Modifier{When: m.When, Multiply: m.Multiply})
		}
	}
	return usage.ApplyModifiers(lines, mods)
}
