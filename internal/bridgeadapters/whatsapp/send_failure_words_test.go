package whatsapp

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"go.mau.fi/whatsmeow"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/whatsapplive"
)

// The words for a refused file depend on the text this adapter records.
func TestARefusedFileIsDescribedByWhatRefusedIt(t *testing.T) {
	for _, test := range []struct {
		err   error
		words string
		retry bool
	}{
		{fmt.Errorf("convert GIF: %w", whatsapplive.ErrMediaTranscoderUnavailable), "needs ffmpeg", true},
		{whatsmeow.ErrNotLoggedIn, "signed out of WhatsApp", true},
		{errors.New("WhatsApp connection is already in progress"), "Not sent.", false},
	} {
		failure := (&Adapter{}).classifyError(test.err, "send_media", "whatsapp_send_media_failed")
		words, retry := bridge.DescribeSendFailure("whatsmeow", string(failure.Class), failure.Operation, failure.Error())
		if !strings.Contains(words, test.words) || retry != test.retry {
			t.Errorf("%v: %q, retry %t; want %q, retry %t", test.err, words, retry, test.words, test.retry)
		}
	}
}
