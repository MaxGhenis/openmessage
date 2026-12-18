//go:build measure

package tools

// Before/after harness for the v2 read N+1 removal (not committed): the MCP
// tools that list conversations and filter in Go, run against store copies
// through the real handlers. Records statements, wall time per round and a
// SHA-256 of the tool result (before and after must match byte for byte).
// Names and numbers drawn from the store are used, never printed.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/maxghenis/openmessage/internal/storage/sqlite/sqlitetest"
	"github.com/maxghenis/openmessage/internal/v2read"
)

type toolMeasurement struct {
	Store      string    `json:"store"`
	Surface    string    `json:"surface"`
	Name       string    `json:"name"`
	Statements int       `json:"statements"`
	Millis     []float64 `json:"ms"`
	BodySHA256 string    `json:"body_sha256"`
	BodyBytes  int       `json:"body_bytes"`
}

func TestMeasureToolReadPaths(t *testing.T) {
	stores := strings.Split(os.Getenv("OM_MEASURE_STORES"), ",")
	if len(stores) == 0 || stores[0] == "" {
		t.Skip("OM_MEASURE_STORES not set")
	}
	rounds, _ := strconv.Atoi(os.Getenv("OM_MEASURE_ROUNDS"))
	if rounds <= 0 {
		rounds = 5
	}
	out, err := os.OpenFile(os.Getenv("OM_MEASURE_OUT"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	a := testApp(t)
	for _, path := range stores {
		store, counter, err := sqlitetest.OpenCounting(path)
		if err != nil {
			t.Fatalf("open %s: %v", path, err)
		}
		raw := sqlitetest.OpenRaw(t, path)
		// The busiest SMS conversation's peer: its name for the person tools
		// and its number for the client-mode send lookup.
		var peerName, peerNumber string
		if err := raw.QueryRow(`
			SELECT COALESCE(NULLIF(trim(cp.display_name), ''), i.display_name), i.canonical_value
			FROM messages m
			JOIN accounts a ON a.account_id = m.account_id AND a.bridge_key = 'google_messages'
			JOIN conversations c ON c.conversation_id = m.conversation_id AND c.kind = 'direct'
			JOIN conversation_participants cp ON cp.conversation_id = c.conversation_id
			JOIN identities i ON i.identity_id = cp.identity_id AND i.is_self = 0
			GROUP BY m.conversation_id, cp.identity_id
			ORDER BY COUNT(*) DESC, m.conversation_id
			LIMIT 1`).Scan(&peerName, &peerNumber); err != nil {
			t.Fatal(err)
		}
		if words := strings.Fields(peerName); len(words) > 0 {
			peerName = words[0]
		}
		reads := v2read.New(store)
		options := Options{Reads: reads, V2Primary: true}
		listConversations := listConversationsHandler(a, options)
		personMessages := getPersonMessagesHandler(a, options)
		personRange := getPersonMessagesRangeHandler(a, options)
		calls := []struct {
			name string
			call func() (any, error)
		}{
			{"list_conversations source_platform=whatsapp limit=20", func() (any, error) {
				return listConversations(context.Background(), toolRequest(map[string]any{"source_platform": "whatsapp", "limit": 20}))
			}},
			{"list_conversations source_platform=signal limit=50", func() (any, error) {
				return listConversations(context.Background(), toolRequest(map[string]any{"source_platform": "signal", "limit": 50}))
			}},
			{"list_conversations limit=20", func() (any, error) {
				return listConversations(context.Background(), toolRequest(map[string]any{"limit": 20}))
			}},
			{"get_person_messages name=<busiest SMS peer> limit=50", func() (any, error) {
				return personMessages(context.Background(), toolRequest(map[string]any{"name": peerName, "limit": 50}))
			}},
			{"get_person_messages_range name=<busiest SMS peer> 2020-01-01..2030-12-31 limit=500", func() (any, error) {
				return personRange(context.Background(), toolRequest(map[string]any{"name": peerName, "after": "2020-01-01", "before": "2030-12-31", "limit": 500}))
			}},
			{"findDirectSMSConversation(<busiest SMS peer number>)", func() (any, error) {
				return findDirectSMSConversation(reads, peerNumber)
			}},
			{"findDirectSMSConversation(unmatched number)", func() (any, error) {
				return findDirectSMSConversation(reads, "+1 (555) 555-0123")
			}},
		}
		for _, call := range calls {
			run := func() (string, int, int) {
				counter.Reset()
				result, err := call.call()
				if err != nil {
					t.Fatalf("%s: %v", call.name, err)
				}
				body, _ := json.Marshal(result)
				sum := sha256.Sum256(body)
				return hex.EncodeToString(sum[:]), len(body), counter.Count()
			}
			hash, size, statements := run()
			m := toolMeasurement{Store: filepath.Base(filepath.Dir(path)), Surface: "mcp", Name: call.name, Statements: statements, BodySHA256: hash, BodyBytes: size}
			for round := 0; round < rounds; round++ {
				start := time.Now()
				roundHash, _, _ := run()
				m.Millis = append(m.Millis, float64(time.Since(start).Microseconds())/1000)
				if roundHash != hash {
					t.Fatalf("%s: result changed between rounds", call.name)
				}
			}
			line, _ := json.Marshal(m)
			_, _ = out.Write(append(line, '\n'))
			t.Logf("%s %s: %d statements, %v ms", m.Store, m.Name, m.Statements, m.Millis)
		}
		_ = store.Close()
	}
}
