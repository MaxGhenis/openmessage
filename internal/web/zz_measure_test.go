//go:build measure

package web

// Before/after harness for the v2 read N+1 removal (not committed). The same
// file runs on origin/main (plus the statement-counting seam only) and on the
// branch. For each store copy it serves the UI's hot requests through the real
// handler and records, per request: v2 statements, wall time per round, and a
// SHA-256 of the response body (before and after must match byte for byte).
//
// OM_MEASURE_STORES=path1,path2  OM_MEASURE_ROUNDS=5  OM_MEASURE_OUT=out.jsonl

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/storage/sqlite/sqlitetest"
	"github.com/maxghenis/openmessage/internal/v2read"
)

type measurement struct {
	Store      string    `json:"store"`
	Surface    string    `json:"surface"`
	Name       string    `json:"name"`
	Statements int       `json:"statements"`
	Millis     []float64 `json:"ms"`
	BodySHA256 string    `json:"body_sha256"`
	BodyBytes  int       `json:"body_bytes"`
}

func measureEnv(t *testing.T) ([]string, int, *os.File) {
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
	t.Cleanup(func() { _ = out.Close() })
	return stores, rounds, out
}

func storeLabel(path string) string { return filepath.Base(filepath.Dir(path)) }

func TestMeasureWebReadPaths(t *testing.T) {
	stores, rounds, out := measureEnv(t)
	legacy, err := db.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer legacy.Close()
	for _, path := range stores {
		store, counter, err := sqlitetest.OpenCounting(path)
		if err != nil {
			t.Fatalf("open %s: %v", path, err)
		}
		raw := sqlitetest.OpenRaw(t, path)
		var busiest, median string
		if err := raw.QueryRow(`SELECT conversation_id FROM messages GROUP BY conversation_id ORDER BY COUNT(*) DESC, conversation_id LIMIT 1`).Scan(&busiest); err != nil {
			t.Fatal(err)
		}
		if err := raw.QueryRow(`SELECT conversation_id FROM (SELECT conversation_id, COUNT(*) n FROM messages GROUP BY conversation_id ORDER BY n, conversation_id) LIMIT 1 OFFSET (SELECT COUNT(DISTINCT conversation_id)/2 FROM messages)`).Scan(&median); err != nil {
			t.Fatal(err)
		}
		handler := APIHandlerWithOptions(legacy, nil, zerolog.Nop(), nil, APIOptions{
			Reads:     v2read.New(store),
			V2Primary: true,
		})
		requests := []struct{ name, path string }{
			{"GET /api/conversations?limit=200", "/api/conversations?limit=200"},
			{"GET /api/conversations?limit=50", "/api/conversations?limit=50"},
			{"GET thread (busiest) ?limit=100", "/api/conversations/" + busiest + "/messages?limit=100"},
			{"GET thread (median) ?limit=100", "/api/conversations/" + median + "/messages?limit=100"},
			{"GET /api/search?q=the&limit=30", "/api/search?q=the&limit=30"},
			{"GET /api/search?q=ok&limit=50", "/api/search?q=ok&limit=50"},
			{"GET /api/search/messages?q=the&limit=50", "/api/search/messages?q=the&limit=50"},
			{"GET /api/search/messages?q=the&limit=500", "/api/search/messages?q=the&limit=500"},
		}
		for _, request := range requests {
			serve := func() (string, int, int) {
				counter.Reset()
				recorder := httptest.NewRecorder()
				handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "http://127.0.0.1"+request.path, nil))
				if recorder.Code != http.StatusOK {
					t.Fatalf("%s: %d %s", request.name, recorder.Code, recorder.Body.String())
				}
				sum := sha256.Sum256(recorder.Body.Bytes())
				return hex.EncodeToString(sum[:]), recorder.Body.Len(), counter.Count()
			}
			hash, size, statements := serve() // warm-up
			m := measurement{Store: storeLabel(path), Surface: "web", Name: request.name, Statements: statements, BodySHA256: hash, BodyBytes: size}
			for round := 0; round < rounds; round++ {
				start := time.Now()
				roundHash, _, _ := serve()
				m.Millis = append(m.Millis, float64(time.Since(start).Microseconds())/1000)
				if roundHash != hash {
					t.Fatalf("%s: body changed between rounds", request.name)
				}
			}
			line, _ := json.Marshal(m)
			_, _ = out.Write(append(line, '\n'))
			t.Logf("%s %s: %d statements, %v ms", m.Store, m.Name, m.Statements, m.Millis)
		}
		_ = store.Close()
	}
}
