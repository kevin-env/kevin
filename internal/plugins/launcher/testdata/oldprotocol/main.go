// Command oldprotocol is a plugin that advertises protocol version 2, which a
// supervisor must refuse.
package main

import (
	goplugin "github.com/hashicorp/go-plugin"

	"github.com/kevin-env/kevin/internal/plugins/wire"
)

func main() {
	handshake := wire.Handshake
	handshake.ProtocolVersion = 2
	goplugin.Serve(&goplugin.ServeConfig{
		HandshakeConfig: handshake,
		Plugins:         goplugin.PluginSet{wire.Name: &wire.GRPCPlugin{}},
		GRPCServer:      goplugin.DefaultGRPCServer,
	})
}
