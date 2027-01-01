package gateway

import (
	"os"
	"path/filepath"

	"github.com/m-rk/agentmux/daemon/internal/gatewayapi"
)

const (
	// maxPictureBytes bounds a request body, and all the command prints. It
	// holds a 1 MiB piece in base64 with room for what goes around it.
	maxPictureBytes = 3 << 19
	// maxPictureCommands bounds how many picture commands run at once.
	maxPictureCommands = 2
)

// DefaultPictureLimit is the picture operations' own limit. A page and its
// pictures take many pieces.
var DefaultPictureLimit = Limit{PerMinute: 240, Burst: 20}

// DefaultPictureSettingsPath is ~/.config/agentmux/gateway-pictures.yaml.
func DefaultPictureSettingsPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".config", "agentmux", "gateway-pictures.yaml")
}

func (s *Server) pictureOps() commandOps {
	return commandOps{
		one: "picture", many: "pictures", settings: s.pictureSettings, limiter: s.pictures, slots: s.pictureSlots,
		timeout: s.jobTimeout, contract: gatewayapi.PictureContract, maxBody: maxPictureBytes, maxReply: maxPictureBytes,
	}
}
