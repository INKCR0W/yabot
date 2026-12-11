package settings

import (
	"context"
	"log/slog"
)

func (r *Registry) reportPatch(ctx context.Context, chatID int64, feature string, err error) {
	expected := r.countPatch(err)
	if r.log == nil || err == nil {
		return
	}
	level, message := slog.LevelError, "settings patch failed"
	if expected {
		level, message = slog.LevelInfo, "settings patch rejected"
	}
	r.log.Log(context.WithoutCancel(ctx), level, message, "chat_id", chatID, "feature", feature, "error", err)
}
