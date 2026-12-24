package ops

import (
	"errors"
	"os"
	"strings"

	"github.com/m-rk/agentmux/daemon/internal/address"
	"github.com/m-rk/agentmux/daemon/internal/catalogue"
	"github.com/m-rk/agentmux/daemon/internal/runas"
	"github.com/m-rk/agentmux/daemon/internal/safesend"
)

// runCataloguePaths are the catalogue config and the models' last checks a
// run's -model is judged by; replaceable in tests.
var runCataloguePaths = func() (config, tests string) {
	return catalogue.DefaultPath(), catalogue.ModelTestsPath(runas.CurrentUserHome())
}

// CheckRunModel refuses a run's -model that this machine's catalogue does
// not offer for runner on host (AMUX-183), whoever makes the model. No
// -model is nothing to check: the instance runs on what it has. A machine
// with no catalogue file has nothing to check against and passes; a run
// that came through a gateway was then checked by the caller's catalogue.
func CheckRunModel(runner, host, model string) error {
	model = strings.TrimSpace(model)
	if model == "" {
		return nil
	}
	path, testsPath := runCataloguePaths()
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	cfg, err := catalogue.Load(path)
	if err != nil {
		return Refuse(safesend.ReasonFailed, "reading the model catalogue: %v", err)
	}
	host = address.Canonical(host)
	local := host == address.LocalHostName()
	onHost := func(h string) bool {
		return h == "local" && local || address.Canonical(h) == host
	}
	if err := catalogue.Offered(cfg, catalogue.LoadModelTests(testsPath), runner, model, onHost); err != nil {
		return Refuse(safesend.ReasonUnsupported, "%v; `agentmux models list` shows what can run", err)
	}
	return nil
}
