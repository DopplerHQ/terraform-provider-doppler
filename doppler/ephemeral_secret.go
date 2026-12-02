package doppler

import (
	"context"
	"errors"
	"fmt"

	"github.com/hashicorp/terraform-plugin-go/tfprotov5"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
)

const ephemeralSecret = "doppler_secret"

var ephemeralSecretSchema = &tfprotov5.Schema{Block: &tfprotov5.SchemaBlock{
	Description: "Reads a single Doppler secret during an operation without saving its value in plan or state.",
	Attributes: []*tfprotov5.SchemaAttribute{
		{Name: "project", Type: tftypes.String, Required: true, Description: "The Doppler project slug."},
		{Name: "config", Type: tftypes.String, Required: true, Description: "The Doppler config slug."},
		{Name: "name", Type: tftypes.String, Required: true, Description: "The name of the secret."},
		{Name: "value", Type: tftypes.String, Computed: true, Sensitive: true, Description: "The computed secret value, with Doppler references resolved."},
	},
}}

// The SDK serves managed resources, data sources and provider configuration.
// This adapter implements the ephemeral RPCs using the same authenticated client.
type providerServer struct {
	tfprotov5.ProviderServer
	sdk *schema.Provider
}

func NewProviderServer() tfprotov5.ProviderServer {
	sdk := Provider()
	return &providerServer{ProviderServer: sdk.GRPCProvider(), sdk: sdk}
}

func (s *providerServer) GetMetadata(ctx context.Context, req *tfprotov5.GetMetadataRequest) (*tfprotov5.GetMetadataResponse, error) {
	resp, err := s.ProviderServer.GetMetadata(ctx, req)
	if err == nil {
		resp.EphemeralResources = append(resp.EphemeralResources, tfprotov5.EphemeralResourceMetadata{TypeName: ephemeralSecret})
	}
	return resp, err
}

func (s *providerServer) GetProviderSchema(ctx context.Context, req *tfprotov5.GetProviderSchemaRequest) (*tfprotov5.GetProviderSchemaResponse, error) {
	resp, err := s.ProviderServer.GetProviderSchema(ctx, req)
	if err == nil {
		resp.EphemeralResourceSchemas[ephemeralSecret] = ephemeralSecretSchema
	}
	return resp, err
}

type secretLookup struct {
	attributes            map[string]tftypes.Value
	project, config, name string
}

func decodeLookup(config *tfprotov5.DynamicValue, allowUnknown bool) (secretLookup, error) {
	var lookup secretLookup
	if config == nil {
		return lookup, errors.New("secret lookup configuration is required")
	}
	v, err := config.Unmarshal(ephemeralSecretSchema.ValueType())
	if err != nil {
		return lookup, err
	}
	if err := v.As(&lookup.attributes); err != nil {
		return lookup, err
	}
	for _, input := range []struct {
		name string
		dest *string
	}{
		{"project", &lookup.project}, {"config", &lookup.config}, {"name", &lookup.name},
	} {
		field := lookup.attributes[input.name]
		if allowUnknown && !field.IsKnown() {
			continue
		}
		if !field.IsKnown() || field.IsNull() || field.As(input.dest) != nil || *input.dest == "" {
			return lookup, fmt.Errorf("%s must be a non-empty string", input.name)
		}
	}
	return lookup, nil
}

func secretDiagnostic(summary, detail string) []*tfprotov5.Diagnostic {
	return []*tfprotov5.Diagnostic{{Severity: tfprotov5.DiagnosticSeverityError, Summary: summary, Detail: detail}}
}

func (s *providerServer) ValidateEphemeralResourceConfig(ctx context.Context, req *tfprotov5.ValidateEphemeralResourceConfigRequest) (*tfprotov5.ValidateEphemeralResourceConfigResponse, error) {
	if req.TypeName != ephemeralSecret {
		return s.ProviderServer.ValidateEphemeralResourceConfig(ctx, req)
	}
	resp := &tfprotov5.ValidateEphemeralResourceConfigResponse{}
	if _, err := decodeLookup(req.Config, true); err != nil {
		resp.Diagnostics = secretDiagnostic("Invalid Doppler secret lookup", err.Error())
	}
	return resp, nil
}

func (s *providerServer) OpenEphemeralResource(ctx context.Context, req *tfprotov5.OpenEphemeralResourceRequest) (*tfprotov5.OpenEphemeralResourceResponse, error) {
	if req.TypeName != ephemeralSecret {
		return s.ProviderServer.OpenEphemeralResource(ctx, req)
	}
	resp := &tfprotov5.OpenEphemeralResourceResponse{}
	lookup, err := decodeLookup(req.Config, false)
	if err != nil {
		resp.Diagnostics = secretDiagnostic("Invalid Doppler secret lookup", err.Error())
		return resp, nil
	}
	client, ok := s.sdk.Meta().(APIClient)
	if !ok {
		resp.Diagnostics = secretDiagnostic("Doppler client unavailable", "Configure the provider before reading a secret.")
		return resp, nil
	}
	secret, err := client.GetSecret(ctx, lookup.project, lookup.config, lookup.name)
	if err != nil {
		// API errors may include arbitrary response text. Only expose the status.
		detail := "Check that the secret exists and the configured identity can read it."
		var apiErr *APIError
		if errors.As(err, &apiErr) && apiErr.statusCode() > 0 {
			detail = fmt.Sprintf("Doppler returned HTTP %d. %s", apiErr.statusCode(), detail)
		}
		resp.Diagnostics = secretDiagnostic("Unable to read Doppler secret", detail)
		return resp, nil
	}
	if secret.Value.Computed == nil {
		resp.Diagnostics = secretDiagnostic("Doppler secret value unavailable", "The named secret has no readable computed value.")
		return resp, nil
	}
	lookup.attributes["value"] = tftypes.NewValue(tftypes.String, *secret.Value.Computed)
	typ := ephemeralSecretSchema.ValueType()
	result, err := tfprotov5.NewDynamicValue(typ, tftypes.NewValue(typ, lookup.attributes))
	if err != nil {
		return nil, err
	}
	resp.Result = &result
	return resp, nil
}

// Reading an existing secret creates no lease or external resource to release.
func (s *providerServer) CloseEphemeralResource(ctx context.Context, req *tfprotov5.CloseEphemeralResourceRequest) (*tfprotov5.CloseEphemeralResourceResponse, error) {
	if req.TypeName != ephemeralSecret {
		return s.ProviderServer.CloseEphemeralResource(ctx, req)
	}
	return &tfprotov5.CloseEphemeralResourceResponse{}, nil
}
