//go:build !darwin

// 本地网络隐私是 Apple 平台特性;Linux/其他平台零行为、零开销。
package localnet

import (
	"context"
	"log/slog"
)

func requestOnStart(context.Context, *slog.Logger) {}

func supported() bool { return false }

func currentState() State { return StateUnknown }

func stateOf(string) State { return StateUnknown }
