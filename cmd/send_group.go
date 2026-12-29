package cmd

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"

	"github.com/maxghenis/openmessage/internal/app"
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

	convResp, err := app.GetOrCreateGoogleGroupConversation(context.Background(), cli.GM, phones, "")
	if err != nil {
		a.HandleGoogleAuthExpiredError(err)
		return fmt.Errorf("get/create group conversation: %w", err)
	}

	conv := convResp.GetConversation()
	if conv == nil || strings.TrimSpace(conv.GetConversationID()) == "" {
		return fmt.Errorf("no conversation returned (status: %s)", convResp.GetStatus().String())
	}

	participantID, sim := app.ExtractSIMAndParticipant(conv)
	payload := app.BuildSendPayloadWithTmpID(conv.GetConversationID(), message, "", participantID, sim, app.NewGoogleWireTmpID())
	resp, err := cli.GM.SendMessage(context.Background(), payload)
	for _, wait := range []time.Duration{3 * time.Second, 6 * time.Second} {
		if err != nil || !app.IsTransientGoogleSendFailure(resp.GetStatus()) {
			break
		}
		time.Sleep(wait)
		resp, err = cli.GM.SendMessage(context.Background(), payload)
	}
	if err != nil {
		a.HandleGoogleAuthExpiredError(err)
		return fmt.Errorf("send: %w", err)
	}
	if resp.GetStatus() != gmproto.SendMessageResponse_SUCCESS {
		return fmt.Errorf("%s", app.GoogleSendRejectedMessage(resp.GetStatus().String(), a.GooglePhoneResponding()))
	}

	logger.Info().
		Str("conversation", conv.GetConversationID()).
		Str("recipients", strings.Join(phones, ", ")).
		Msg("Group message sent")
	return nil
}
