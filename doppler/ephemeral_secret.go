package doppler

import (
	"context"
	"errors"
	"fmt"

	"github.com/hashicorp/terraform-plugin-go/tfprotov5"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
)

const (
	ephemeralSecret  = "doppler_secret"
	ephemeralSecrets = "doppler_secrets"
)

var ephemeralSecretSchema = &tfprotov5.Schema{Block: &tfprotov5.SchemaBlock{
	Description: "Reads a single Doppler secret during an operation without saving its value in plan or state.",
	Attributes: []*tfprotov5.SchemaAttribute{
		{Name: "project", Type: tftypes.String, Required: true, Description: "The Doppler project slug."},
		{Name: "config", Type: tftypes.String, Required: true, Description: "The Doppler config slug."},
		{Name: "name", Type: tftypes.String, Required: true, Description: "The name of the secret."},
		{Name: "value", Type: tftypes.String, Computed: true, Sensitive: true, Description: "The computed secret value, with Doppler references resolved."},
	},
}}

var ephemeralSecretsSchema = &tfprotov5.Schema{Block: &tfprotov5.SchemaBlock{
	Description: "Reads the computed secrets in a Doppler config without saving their values in plan or state.",
	Attributes: []*tfprotov5.SchemaAttribute{
		{Name: "project", Type: tftypes.String, Optional: true, Description: "The Doppler project slug. Required for personal tokens."},
		{Name: "config", Type: tftypes.String, Optional: true, Description: "The Doppler config slug. Required for personal tokens."},
		{Name: "map", Type: tftypes.Map{ElementType: tftypes.String}, Computed: true, Sensitive: true, Description: "A map from secret names to their computed values, with Doppler references resolved."},
	},
}}

var ephemeralSchemas = map[string]*tfprotov5.Schema{
	ephemeralSecret:  ephemeralSecretSchema,
	ephemeralSecrets: ephemeralSecretsSchema,
}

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
		resp.EphemeralResources = append(resp.EphemeralResources,
			tfprotov5.EphemeralResourceMetadata{TypeName: ephemeralSecret},
			tfprotov5.EphemeralResourceMetadata{TypeName: ephemeralSecrets},
		)
	}
	return resp, err
}

func (s *providerServer) GetProviderSchema(ctx context.Context, req *tfprotov5.GetProviderSchemaRequest) (*tfprotov5.GetProviderSchemaResponse, error) {
	resp, err := s.ProviderServer.GetProviderSchema(ctx, req)
	if err == nil {
		for name, schema := range ephemeralSchemas {
			resp.EphemeralResourceSchemas[name] = schema
		}
	}
	return resp, err
}

func decodeLookup(config *tfprotov5.DynamicValue, schema *tfprotov5.Schema, allowUnknown bool) (map[string]tftypes.Value, map[string]string, error) {
	if config == nil {
		return nil, nil, errors.New("secret lookup configuration is required")
	}
	v, err := config.Unmarshal(schema.ValueType())
	if err != nil {
		return nil, nil, err
	}
	var attributes map[string]tftypes.Value
	if err := v.As(&attributes); err != nil {
		return nil, nil, err
	}
	inputs := make(map[string]string, len(attributes))
	for _, attribute := range schema.Block.Attributes {
		if attribute.Computed {
			continue
		}
		field := attributes[attribute.Name]
		if (allowUnknown && !field.IsKnown()) || (attribute.Optional && field.IsNull()) {
			continue
		}
		var value string
		if !field.IsKnown() || field.IsNull() || field.As(&value) != nil || (attribute.Required && value == "") {
			return nil, nil, fmt.Errorf("invalid value for %s", attribute.Name)
		}
		inputs[attribute.Name] = value
	}
	return attributes, inputs, nil
}

func secretDiagnostic(summary, detail string) []*tfprotov5.Diagnostic {
	return []*tfprotov5.Diagnostic{{Severity: tfprotov5.DiagnosticSeverityError, Summary: summary, Detail: detail}}
}

func (s *providerServer) ValidateEphemeralResourceConfig(ctx context.Context, req *tfprotov5.ValidateEphemeralResourceConfigRequest) (*tfprotov5.ValidateEphemeralResourceConfigResponse, error) {
	schema, ok := ephemeralSchemas[req.TypeName]
	if !ok {
		return s.ProviderServer.ValidateEphemeralResourceConfig(ctx, req)
	}
	resp := &tfprotov5.ValidateEphemeralResourceConfigResponse{}
	if _, _, err := decodeLookup(req.Config, schema, true); err != nil {
		resp.Diagnostics = secretDiagnostic("Invalid Doppler secret lookup", err.Error())
	}
	return resp, nil
}

func (s *providerServer) OpenEphemeralResource(ctx context.Context, req *tfprotov5.OpenEphemeralResourceRequest) (*tfprotov5.OpenEphemeralResourceResponse, error) {
	schema, ok := ephemeralSchemas[req.TypeName]
	if !ok {
		return s.ProviderServer.OpenEphemeralResource(ctx, req)
	}
	resp := &tfprotov5.OpenEphemeralResourceResponse{}
	attributes, inputs, err := decodeLookup(req.Config, schema, false)
	if err != nil {
		resp.Diagnostics = secretDiagnostic("Invalid Doppler secret lookup", err.Error())
		return resp, nil
	}
	client, ok := s.sdk.Meta().(APIClient)
	if !ok {
		resp.Diagnostics = secretDiagnostic("Doppler client unavailable", "Configure the provider before reading a secret.")
		return resp, nil
	}
	switch req.TypeName {
	case ephemeralSecret:
		secret, err := client.GetSecret(ctx, inputs["project"], inputs["config"], inputs["name"])
		if err != nil {
			resp.Diagnostics = readSecretDiagnostic(err)
			return resp, nil
		}
		if secret.Value.Computed == nil {
			resp.Diagnostics = secretDiagnostic("Doppler secret value unavailable", "The named secret has no readable computed value.")
			return resp, nil
		}
		attributes["value"] = tftypes.NewValue(tftypes.String, *secret.Value.Computed)
	case ephemeralSecrets:
		secrets, err := client.GetComputedSecrets(ctx, inputs["project"], inputs["config"])
		if err != nil {
			resp.Diagnostics = readSecretDiagnostic(err)
			return resp, nil
		}
		values := make(map[string]tftypes.Value, len(secrets))
		for _, secret := range secrets {
			values[secret.Name] = tftypes.NewValue(tftypes.String, secret.Value)
		}
		attributes["map"] = tftypes.NewValue(tftypes.Map{ElementType: tftypes.String}, values)
	}
	typ := schema.ValueType()
	result, err := tfprotov5.NewDynamicValue(typ, tftypes.NewValue(typ, attributes))
	if err != nil {
		return nil, err
	}
	resp.Result = &result
	return resp, nil
}

func readSecretDiagnostic(err error) []*tfprotov5.Diagnostic {
	// API errors may include arbitrary response text. Only expose the status.
	detail := "Check that the requested secrets exist and the configured identity can read them."
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.statusCode() > 0 {
		detail = fmt.Sprintf("Doppler returned HTTP %d. %s", apiErr.statusCode(), detail)
	}
	return secretDiagnostic("Unable to read Doppler secret", detail)
}

// Reading existing secrets creates no lease or external resource to release.
func (s *providerServer) CloseEphemeralResource(ctx context.Context, req *tfprotov5.CloseEphemeralResourceRequest) (*tfprotov5.CloseEphemeralResourceResponse, error) {
	if _, ok := ephemeralSchemas[req.TypeName]; !ok {
		return s.ProviderServer.CloseEphemeralResource(ctx, req)
	}
	return &tfprotov5.CloseEphemeralResourceResponse{}, nil
}
