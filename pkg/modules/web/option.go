package web

import (
	"fmt"

	"github.com/wax0629/eri/pkg/core"
)

// CapabilityModule is the canonical module capability identifier declared in Runtime.Capabilities.
const CapabilityModule = "pkg/modules/web"

// ModuleOption returns a core.Option that declares the pkg/modules/web capability and registers
// Client.Close to run during Runtime.Shutdown/Close so idle HTTP connections and cached page
// extractions are cleaned up deterministically.
//
// It preserves Layer 4 module isolation by importing only pkg/core without referencing pkg/tools,
// sibling pkg/modules/*, or internal/*.
func ModuleOption(c *Client) core.Option {
	return func(cfg *core.Config) error {
		if c == nil {
			return fmt.Errorf("%w: web client is nil", ErrInvalidConfig)
		}
		return core.WithCapability(core.CapabilityRegistration{
			Module: CapabilityModule,
			Close:  c.Close,
		})(cfg)
	}
}
