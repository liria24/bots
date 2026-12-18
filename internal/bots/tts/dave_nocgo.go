//go:build !cgo || nodave

package tts

import (
	"log/slog"

	"github.com/disgoorg/godave"
)

func newDaveSessionCreateFunc(logger *slog.Logger) godave.SessionCreateFunc {
	if logger != nil {
		logger.Warn("tts built without CGO/libdave; using godave.NewNoopSession (build Docker image with CGO_ENABLED=1 for Discord DAVE E2EE)")
	}
	return godave.NewNoopSession
}
