//go:build !linux && !darwin

package signallive

import (
	"context"
	"errors"
	"io"
)

func startSignalLinkDirect(context.Context, string) (io.ReadCloser, func() error, error) {
	return nil, nil, errors.New("signal-cli QR linking requires a Linux or macOS PTY")
}
