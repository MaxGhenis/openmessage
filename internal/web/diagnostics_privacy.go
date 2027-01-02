package web

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"unicode/utf8"
)

const (
	diagnosticPhone = `\+(?:[\p{Zs}\t.()\[\]-]*[0-9]){7,}`
	diagnosticJID   = `(?i:\+?[0-9]+(?:-[0-9]+)?(?::[0-9]+)?@(?:s\.whatsapp\.net|lid|g\.us|c\.us)\b)`
	diagnosticEmail = `[\pL\pN_%+-][\pL\pN_.%+'-]*@[\pL\pN-]+(?:\.[\pL\pN-]+)+`
)

// Backfill can quote a contact number without a leading plus.
var diagnosticContact = regexp.MustCompile(`(get or create conversation )[+0-9 .()\[\]-]+:`)
var diagnosticHome = regexp.MustCompile(`(?i)([/\\](?:Users|home)[/\\])[^/\\:\r\n]+([/\\:]|$)`)
var diagnosticAccountNumber = regexp.MustCompile(`^\+?([0-9]{7,})(?:$|[:@])`)

func redactDiagnostics(payload map[string]any) (map[string]any, error) {
	// Work on a JSON copy. Bridge snapshots can be structs and status shares
	// cached maps. UseNumber keeps large counters out of float64.
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var data map[string]any
	if err := dec.Decode(&data); err != nil {
		return nil, err
	}

	signal, _ := data["signal"].(map[string]any)
	whatsapp, _ := data["whatsapp"].(map[string]any)
	pattern := diagnosticPhone + "|" + diagnosticJID + "|" + diagnosticEmail
	// An error can quote just the digits from the account or JID.
	for _, account := range []any{signal["account"], whatsapp["account_jid"]} {
		s, _ := account.(string)
		if match := diagnosticAccountNumber.FindStringSubmatch(s); match != nil {
			pattern += `|\b` + match[1] + `\b`
		}
	}
	hide := func(block map[string]any, key string) {
		value := block[key]
		if value == nil || value == "" {
			return
		}
		block[key] = "hidden"
		s := fmt.Sprint(value)
		if utf8.RuneCountInString(s) >= 3 {
			pattern += "|" + regexp.QuoteMeta(s)
		}
	}
	hide(signal, "account")
	hide(whatsapp, "account_jid")
	// Names can be ordinary parts of field names.
	keys, err := regexp.Compile(pattern)
	if err != nil {
		return nil, err
	}
	hide(data, "identity_name")
	hide(whatsapp, "push_name")
	values, err := regexp.Compile(pattern)
	if err != nil {
		return nil, err
	}
	// Match a whole address even when a known value is its prefix.
	keys.Longest()
	values.Longest()
	redactDiagnosticValue(data, keys, values)
	return data, nil
}

func redactDiagnosticValue(value any, keys, values *regexp.Regexp) any {
	switch v := value.(type) {
	case string:
		if v == "hidden" {
			return v
		}
		v = values.ReplaceAllString(v, "hidden")
		v = diagnosticHome.ReplaceAllString(v, "${1}hidden${2}")
		return diagnosticContact.ReplaceAllString(v, "${1}hidden:")
	case []any:
		for i, item := range v {
			v[i] = redactDiagnosticValue(item, keys, values)
		}
	case map[string]any:
		// Give colliding account keys stable suffixes and leave existing keys alone.
		for _, key := range slices.Sorted(maps.Keys(v)) {
			item := redactDiagnosticValue(v[key], keys, values)
			base := keys.ReplaceAllString(key, "hidden")
			delete(v, key)
			dest := base
			for n := 2; ; n++ {
				if _, exists := v[dest]; !exists {
					break
				}
				dest = fmt.Sprintf("%s_%d", base, n)
			}
			v[dest] = item
		}
	}
	return value
}
