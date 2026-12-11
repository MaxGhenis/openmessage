package cmd

import (
	"context"
	"fmt"
	"strings"

	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"

	"github.com/maxghenis/openmessage/internal/app"
	"github.com/maxghenis/openmessage/internal/client"
)

func RunSendGroup(logger zerolog.Logger, phones []string, message string) error {
	return runSendGroupWithDeps(defaultSendGroupCommandDeps(func(phones []string, message string) error {
		return runLegacySendGroup(logger, phones, message)
	}), phones, message)
}

func runLegacySendGroup(logger zerolog.Logger, phones []string, message string) error {
	a, err := app.New(logger)
	if err != nil {
		return fmt.Errorf("init app: %w", err)
	}
	defer a.Close()

	if err := a.LoadAndConnect(); err != nil {
		return fmt.Errorf("connect: %w", err)
	}

	cli := a.GetClient()
	if cli == nil {
		return fmt.Errorf("client not connected")
	}

	convResp, err := cli.GM.GetOrCreateConversation(context.Background(), &gmproto.GetOrCreateConversationRequest{
		Numbers: app.NewContactNumbers(phones),
	})
	if err != nil {
		a.HandleGoogleAuthExpiredError(err)
		return fmt.Errorf("get/create group conversation: %w", err)
	}

	conv := convResp.GetConversation()
	if conv == nil {
		return fmt.Errorf("no conversation returned")
	}
	client.SyncConversationDisplayProtocol(a.Store, logger, conv)

	payload := app.BuildSendPayloadWithTmpID(conv.GetConversationID(), message, "", "", nil, app.NewGoogleWireTmpID())
	_, err = cli.GM.SendMessage(context.Background(), payload)
	if err != nil {
		a.HandleGoogleAuthExpiredError(err)
		return fmt.Errorf("send: %w", err)
	}

	logger.Info().
		Str("conversation", conv.GetConversationID()).
		Str("recipients", strings.Join(phones, ", ")).
		Msg("Group message sent")
	return nil
}
