package tools

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/maxghenis/openmessage/internal/app"
	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/importer"
)

var (
	importGChatDirectory = importer.ImportGChatDirectory
	importSignalDesktop  = func(store *db.Store, imp *importer.SignalDesktop) (*importer.ImportResult, error) {
		return imp.ImportFromDB(store)
	}
)

// importsUnavailableWhileV2Serves explains the refusal on a v2-primary install.
// Every importer writes the legacy store, nothing copies an import into v2, and
// the message reads come from v2 there. So the tool reported an import that
// none of them would show.
const importsUnavailableWhileV2Serves = "not available while v2 is the serving store: " +
	"imports go to the legacy store, but get_messages and the other message reads come from the v2 store, " +
	"so none of them would show the imported messages. Nothing was imported."

func importMessagesTool() mcp.Tool {
	return mcp.NewTool("import_messages",
		mcp.WithDescription("Import messages from external platforms such as Google Chat Takeout, iMessage, WhatsApp exports, and Signal Desktop. Unavailable while v2 is the serving store, because message reads would not show the import."),
		mcp.WithString("source", mcp.Required(), mcp.Description("Source platform: gchat, gchat_conversation, imessage, whatsapp, signal")),
		mcp.WithString("path", mcp.Description("Path to import data (directory for gchat, Signal support dir for signal, file for gchat_conversation/whatsapp, optional for imessage)")),
		mcp.WithString("email", mcp.Description("Your email for gchat imports (marks your messages as is_from_me)")),
		mcp.WithString("name", mcp.Description("Your display name for whatsapp, imessage, or signal imports")),
		mcp.WithString("address", mcp.Description("Your Signal account identifier (usually phone number with country code) for signal imports")),
		mcp.WithDestructiveHintAnnotation(false),
	)
}

func importMessagesHandler(a *app.App, configured ...Options) server.ToolHandlerFunc {
	options := resolvedOptions(a, configured)
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if options.V2Primary {
			return errorResult("import_messages: " + importsUnavailableWhileV2Serves), nil
		}
		args := req.GetArguments()
		source := strArg(args, "source")
		path := strArg(args, "path")
		email := strArg(args, "email")
		name := strArg(args, "name")
		address := strArg(args, "address")

		var result *importer.ImportResult
		var err error

		switch source {
		case "gchat":
			if path == "" {
				return errorResult("path is required for gchat import (Google Chat Takeout Groups directory)"), nil
			}
			result, err = importGChatDirectory(a.Store, path, email)

		case "gchat_conversation":
			if path == "" {
				return errorResult("path is required (path to messages.json)"), nil
			}
			f, ferr := os.Open(path)
			if ferr != nil {
				return errorResult(fmt.Sprintf("open file: %v", ferr)), nil
			}
			defer f.Close()
			imp := &importer.GChat{MyEmail: email}
			result, err = imp.Import(a.Store, f)

		case "imessage":
			imp := &importer.IMessage{DBPath: path, MyName: name}
			result, err = imp.ImportFromDB(a.Store)

		case "whatsapp":
			if path == "" {
				return errorResult("path is required (path to WhatsApp chat.txt export)"), nil
			}
			f, ferr := os.Open(path)
			if ferr != nil {
				return errorResult(fmt.Sprintf("open file: %v", ferr)), nil
			}
			defer f.Close()
			imp := &importer.WhatsApp{MyName: name}
			result, err = imp.Import(a.Store, f)

		case "signal":
			imp := &importer.SignalDesktop{
				SupportDir: path,
				MyName:     name,
				MyAddress:  address,
				SinceMS:    -1,
			}
			result, err = importSignalDesktop(a.Store, imp)

		default:
			return errorResult(fmt.Sprintf("unknown source: %s (supported: gchat, gchat_conversation, imessage, whatsapp, signal)", source)), nil
		}

		if err != nil {
			return errorResult(fmt.Sprintf("import failed: %v", err)), nil
		}

		var sb strings.Builder
		fmt.Fprintf(&sb, "Import complete:\n")
		fmt.Fprintf(&sb, "  Conversations created: %d\n", result.ConversationsCreated)
		if result.ConversationsUpdated > 0 {
			fmt.Fprintf(&sb, "  Conversations updated: %d\n", result.ConversationsUpdated)
		}
		fmt.Fprintf(&sb, "  Messages imported: %d\n", result.MessagesImported)
		if result.MessagesUpdated > 0 {
			fmt.Fprintf(&sb, "  Messages updated: %d\n", result.MessagesUpdated)
		}
		fmt.Fprintf(&sb, "  Messages duplicate: %d\n", result.MessagesDuplicate)
		if len(result.Errors) > 0 {
			fmt.Fprintf(&sb, "  Errors: %d\n", len(result.Errors))
			for _, e := range result.Errors {
				fmt.Fprintf(&sb, "    - %s\n", e)
			}
		}
		return textResult(sb.String()), nil
	}
}
