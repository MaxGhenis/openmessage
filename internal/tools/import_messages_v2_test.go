package tools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/server"
)

// An import goes to the legacy store. Where v2 serves the reads, the tool
// refuses and stores nothing; elsewhere the same call imports the message.
func TestImportMessagesRefusesWhereReadsWouldNotShowIt(t *testing.T) {
	export := filepath.Join(t.TempDir(), "chat.txt")
	if err := os.WriteFile(export, []byte("[3/1/24, 10:00 AM] Bob Example: hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, v2Primary := range []bool{true, false} {
		a := testApp(t)
		s := server.NewMCPServer("import-test", "test")
		RegisterWithOptions(s, a, Options{Reads: a.Store, V2Primary: v2Primary})
		result, err := s.GetTool("import_messages").Handler(context.Background(), toolRequest(map[string]any{
			"source": "whatsapp", "path": export, "name": "Me",
		}))
		if err != nil {
			t.Fatal(err)
		}
		text := resultText(t, result)
		stored, err := a.Store.ListConversations(10)
		if err != nil {
			t.Fatal(err)
		}
		if v2Primary {
			if !result.IsError || !strings.Contains(text, importsUnavailableWhileV2Serves) {
				t.Errorf("v2 serving: result = %q (error %t), want the refusal", text, result.IsError)
			}
			if len(stored) != 0 {
				t.Errorf("v2 serving: a refused import stored %d chats", len(stored))
			}
			continue
		}
		if result.IsError || !strings.Contains(text, "Messages imported: 1") || len(stored) != 1 {
			t.Fatalf("legacy serving: result = %q (error %t) with %d chats, want one imported message", text, result.IsError, len(stored))
		}
		messages, err := a.Store.GetMessagesByConversation(stored[0].ConversationID, 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(messages) != 1 || messages[0].Body != "hello" {
			t.Errorf("legacy serving: stored messages = %+v, want the imported one", messages)
		}
	}
}
