// SPDX-License-Identifier: GPL-3.0-or-later

package node

import (
	"os"
	"testing"

	"github.com/jm2/switchworks/internal/acp/acptest"
	"github.com/jm2/switchworks/internal/codex/codextest"
)

// The test binary doubles as a fake codex app-server (codextest) and fake ACP agent (acptest).
func TestMain(m *testing.M) {
	if codextest.MaybeRun() || acptest.MaybeRun() {
		return
	}
	os.Exit(m.Run())
}
