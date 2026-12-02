package doppler

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/hashicorp/terraform-plugin-go/tfprotov5"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
)

const ephemeralSecrets = "doppler_secrets"

var secretMapType = tftypes.Map{ElementType: tftypes.String}

var ephemeralSecretsSchema = &tfprotov5.Schema{Block: &tfprotov5.SchemaBlock{
	Description: "Reads the computed secrets in a Doppler config without saving their values in plan or state.",
	Attributes: []*tfprotov5.SchemaAttribute{
		{Name: "project", Type: tftypes.String, Optional: true, Description: "The Doppler project slug. Required for personal tokens."},
		{Name: "config", Type: tftypes.String, Optional: true, Description: "The Doppler config slug. Required for personal tokens."},
		{Name: "map", Type: secretMapType, Computed: true, Sensitive: true, Description: "A map from secret names to their computed values, with Doppler references resolved."},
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

func decodeSecretsLookup(config *tfprotov5.DynamicValue) (map[string]tftypes.Value, []*tfprotov5.Diagnostic) {
	if config == nil {
		return nil, secretDiagnostic("Invalid Doppler secret lookup", "Secret lookup configuration is required.")
	}
	v, err := config.Unmarshal(ephemeralSecretsSchema.ValueType())
	if err != nil {
		return nil, secretDiagnostic("Invalid Doppler secret lookup", "Unable to decode the lookup configuration.")
	}
	var attributes map[string]tftypes.Value
	if err := v.As(&attributes); err != nil || attributes == nil {
		return nil, secretDiagnostic("Invalid Doppler secret lookup", "Unable to decode the lookup attributes.")
	}
	if !attributes["map"].IsNull() {
		return nil, []*tfprotov5.Diagnostic{{
			Severity:  tfprotov5.DiagnosticSeverityError,
			Summary:   "Cannot configure a read-only attribute",
			Detail:    "Doppler supplies this attribute when the ephemeral resource is opened.",
			Attribute: tftypes.NewAttributePath().WithAttributeName("map"),
		}}
	}
	return attributes, nil
}

func secretDiagnostic(summary, detail string) []*tfprotov5.Diagnostic {
	return []*tfprotov5.Diagnostic{{Severity: tfprotov5.DiagnosticSeverityError, Summary: summary, Detail: detail}}
}

func (s *providerServer) ValidateEphemeralResourceConfig(ctx context.Context, req *tfprotov5.ValidateEphemeralResourceConfigRequest) (*tfprotov5.ValidateEphemeralResourceConfigResponse, error) {
	if req.TypeName != ephemeralSecrets {
		return s.ProviderServer.ValidateEphemeralResourceConfig(ctx, req)
	}
	_, diagnostics := decodeSecretsLookup(req.Config)
	return &tfprotov5.ValidateEphemeralResourceConfigResponse{Diagnostics: diagnostics}, nil
}

func (s *providerServer) OpenEphemeralResource(ctx context.Context, req *tfprotov5.OpenEphemeralResourceRequest) (*tfprotov5.OpenEphemeralResourceResponse, error) {
	if req.TypeName != ephemeralSecrets {
		return s.ProviderServer.OpenEphemeralResource(ctx, req)
	}
	resp := &tfprotov5.OpenEphemeralResourceResponse{}
	attributes, diagnostics := decodeSecretsLookup(req.Config)
	if len(diagnostics) > 0 {
		resp.Diagnostics = diagnostics
		return resp, nil
	}
	var project, config string
	if attributes["project"].As(&project) != nil || attributes["config"].As(&config) != nil {
		resp.Diagnostics = secretDiagnostic("Invalid Doppler secret lookup", "Project and config must be known before reading secrets.")
		return resp, nil
	}
	client, ok := s.sdk.Meta().(APIClient)
	if !ok {
		resp.Diagnostics = secretDiagnostic("Doppler client unavailable", "Configure the provider before reading a secret.")
		return resp, nil
	}
	secrets, err := client.GetComputedSecrets(ctx, project, config)
	if err != nil {
		resp.Diagnostics = readSecretDiagnostic(err)
		return resp, nil
	}
	values := make(map[string]tftypes.Value, len(secrets))
	for _, secret := range secrets {
		values[secret.Name] = tftypes.NewValue(tftypes.String, secret.Value)
	}
	attributes["map"] = tftypes.NewValue(secretMapType, values)
	typ := ephemeralSecretsSchema.ValueType()
	result, err := tfprotov5.NewDynamicValue(typ, tftypes.NewValue(typ, attributes))
	if err != nil {
		return nil, err
	}
	resp.Result = &result
	return resp, nil
}

func readSecretDiagnostic(err error) []*tfprotov5.Diagnostic {
	const summary = "Unable to read Doppler secret"
	// Use the error type and status only. Response text and URLs can contain sensitive data.
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		return secretDiagnostic(summary, "The Doppler secret lookup failed.")
	}
	status := apiErr.statusCode()
	var detail string
	switch {
	case errors.Is(apiErr.Err, context.Canceled):
		detail = "The request to Doppler was canceled."
	case errors.Is(apiErr.Err, context.DeadlineExceeded):
		detail = "The request to Doppler timed out."
	case status == 0:
		detail = "Unable to contact the Doppler API. Check connectivity and the configured API host."
	case isSuccess(status):
		detail = "The Doppler API response could not be read or decoded."
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		detail = "Check that the configured identity can read the requested secrets."
	case status == http.StatusNotFound:
		detail = "Check that the requested project and config exist."
	case status == http.StatusTooManyRequests:
		detail = "Doppler rate limited the request. Try again later."
	case status >= http.StatusInternalServerError:
		detail = "Doppler encountered a server error. Try again later."
	default:
		detail = "Doppler rejected the secret lookup. Check the lookup configuration."
	}
	if status > 0 {
		detail = fmt.Sprintf("Doppler returned HTTP %d. %s", status, detail)
	}
	return secretDiagnostic(summary, detail)
}

// Reading existing secrets creates no lease or external resource to release.
func (s *providerServer) CloseEphemeralResource(ctx context.Context, req *tfprotov5.CloseEphemeralResourceRequest) (*tfprotov5.CloseEphemeralResourceResponse, error) {
	if req.TypeName != ephemeralSecrets {
		return s.ProviderServer.CloseEphemeralResource(ctx, req)
	}
	return &tfprotov5.CloseEphemeralResourceResponse{}, nil
}
