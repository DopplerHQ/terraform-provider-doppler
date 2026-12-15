package doppler

import (
	"context"

	"github.com/hashicorp/terraform-plugin-go/tfprotov5"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
)

// The SDK serves managed resources, data sources and provider configuration.
// This adapter implements the ephemeral RPCs using the same authenticated client.
type providerServer struct {
	tfprotov5.ProviderServer
	grpc *schema.GRPCProviderServer
	sdk  *schema.Provider
}

// NewProviderServer creates the protocol v5 server used by the provider plugin.
func NewProviderServer() tfprotov5.ProviderServer {
	sdk := Provider()
	grpc := schema.NewGRPCProviderServer(sdk)
	return &providerServer{ProviderServer: grpc, grpc: grpc, sdk: sdk}
}

func (s *providerServer) GetMetadata(ctx context.Context, req *tfprotov5.GetMetadataRequest) (*tfprotov5.GetMetadataResponse, error) {
	resp, err := s.ProviderServer.GetMetadata(ctx, req)
	if err == nil {
		resp.EphemeralResources = append(resp.EphemeralResources,
			tfprotov5.EphemeralResourceMetadata{TypeName: ephemeralSecrets},
		)
	}
	return resp, err
}

func (s *providerServer) GetProviderSchema(ctx context.Context, req *tfprotov5.GetProviderSchemaRequest) (*tfprotov5.GetProviderSchemaResponse, error) {
	resp, err := s.ProviderServer.GetProviderSchema(ctx, req)
	if err == nil {
		resp.EphemeralResourceSchemas[ephemeralSecrets] = ephemeralSecretsSchema
	}
	return resp, err
}
