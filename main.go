package main

import (
	"github.com/hashicorp/terraform-plugin-sdk/v2/plugin"

	"github.com/DopplerHQ/terraform-provider-doppler/doppler"
)

func main() {
	plugin.Serve(&plugin.ServeOpts{
		GRPCProviderFunc: doppler.NewProviderServer,
	})
}
