package web

import (
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
)

// maxSentKeys is twice what the web page can have queued.
const maxSentKeys = 100

// handleSentKeys answers GET /api/sent-keys?conversation_id=...&key=...&key=...
// with {"sent": [...]}, those of the idempotency keys whose send the server
// already took care of. A page that never got the answer to a send asks here.
func handleSentKeys(store *db.Store, v2 *V2Options) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		conversationID := strings.TrimSpace(r.URL.Query().Get("conversation_id"))
		keys := r.URL.Query()["key"]
		if conversationID == "" || len(keys) == 0 {
			httpError(w, "conversation_id and key are required", http.StatusBadRequest)
			return
		}
		if len(keys) > maxSentKeys {
			httpError(w, fmt.Sprintf("at most %d keys", maxSentKeys), http.StatusBadRequest)
			return
		}
		var outbox *sqlite.OutboxRepository
		if v2 != nil && v2.V2Store != nil {
			var err error
			if outbox, err = sqlite.NewOutboxRepository(v2.V2Store, time.Now); err != nil {
				httpError(w, "open outbox: "+err.Error(), http.StatusInternalServerError)
				return
			}
		}
		sent := []string{}
		for _, key := range keys {
			known, err := store.OutgoingSendWentOut(conversationID, key)
			if err == nil && !known && outbox != nil {
				known, err = outbox.HoldsIntent(r.Context(), conversationID, key)
			}
			if err != nil {
				httpError(w, "look up sent keys: "+err.Error(), http.StatusInternalServerError)
				return
			}
			if known {
				sent = append(sent, key)
			}
		}
		writeJSON(w, map[string]any{"sent": sent})
	}
}
