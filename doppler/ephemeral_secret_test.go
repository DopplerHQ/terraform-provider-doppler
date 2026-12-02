package doppler

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tfprotov5"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestValidateEphemeralSecretLookup(t *testing.T) {
	for _, tc := range []struct {
		name, resource, readOnly string
		inputs                   map[string]any
	}{
		{
			name: "configured value", resource: ephemeralSecret, readOnly: "value",
			inputs: map[string]any{"project": "example", "config": "dev", "name": "SECRET", "value": "synthetic-configured-value"},
		},
		{
			name: "configured empty map", resource: ephemeralSecrets, readOnly: "map",
			inputs: map[string]any{"map": map[string]tftypes.Value{}},
		},
		{
			name: "configured unknown map", resource: ephemeralSecrets, readOnly: "map",
			inputs: map[string]any{"map": tftypes.UnknownValue},
		},
		{
			name: "unknown lookup input", resource: ephemeralSecret,
			inputs: map[string]any{"project": "example", "config": "dev", "name": tftypes.UnknownValue},
		},
		{name: "omitted scope uses config token", resource: ephemeralSecrets},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := NewProviderServer()
			config := protocolConfig(t, ephemeralSchemas[tc.resource], tc.inputs)
			resp, err := provider.ValidateEphemeralResourceConfig(t.Context(), &tfprotov5.ValidateEphemeralResourceConfigRequest{
				TypeName: tc.resource, Config: &config,
			})
			if err != nil {
				t.Fatal(err)
			}
			if tc.readOnly == "" {
				if len(resp.Diagnostics) != 0 {
					t.Fatal("expected validation to pass")
				}
				return
			}
			expectedPath := tftypes.NewAttributePath().WithAttributeName(tc.readOnly)
			if len(resp.Diagnostics) != 1 || resp.Diagnostics[0].Severity != tfprotov5.DiagnosticSeverityError ||
				resp.Diagnostics[0].Summary != "Cannot configure a read-only attribute" ||
				!expectedPath.Equal(resp.Diagnostics[0].Attribute) {
				t.Fatal("expected an error pointing to the read-only attribute")
			}
		})
	}
}

func TestOpenEphemeralSecret(t *testing.T) {
	const dummy = "synthetic-secret-value"
	for _, tc := range []struct {
		name, body, wantValue, wantError string
		status                           int
	}{
		{name: "computed value", body: `{"value":{"raw":"reference","computed":"synthetic-secret-value"}}`, wantValue: dummy, status: http.StatusOK},
		{name: "empty value", body: `{"value":{"computed":""}}`, status: http.StatusOK},
		{name: "restricted", body: `{"value":{"computedVisibility":"restricted"}}`, wantError: "Doppler secret value unavailable", status: http.StatusOK},
		{name: "API error hides response", body: `{"messages":["synthetic-secret-value"]}`, wantError: "Unable to read Doppler secret", status: http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				token, _, _ := r.BasicAuth()
				if r.Method != http.MethodGet || r.URL.Path != "/v3/configs/config/secret" ||
					r.URL.Query().Encode() != "config=dev&name=SECRET&project=example" || token != "test-token" {
					t.Error("unexpected Doppler request")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = fmt.Fprint(w, tc.body)
			}))
			defer server.Close()

			ctx := t.Context()
			provider, secretSchema := configureEphemeralProvider(t, ctx, server.URL, ephemeralSecret)
			config := protocolConfig(t, secretSchema, map[string]any{"project": "example", "config": "dev", "name": "SECRET"})
			opened, err := provider.OpenEphemeralResource(ctx, &tfprotov5.OpenEphemeralResourceRequest{TypeName: ephemeralSecret, Config: &config})
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantError != "" {
				if opened.Result != nil || len(opened.Diagnostics) != 1 || opened.Diagnostics[0].Summary != tc.wantError {
					t.Fatal("expected one diagnostic and no secret")
				}
				if strings.Contains(opened.Diagnostics[0].Detail, dummy) {
					t.Fatal("diagnostic contained the API response value")
				}
				return
			}
			if len(opened.Diagnostics) != 0 || opened.Result == nil {
				t.Fatal("expected a result with no diagnostics")
			}
			result, err := opened.Result.Unmarshal(secretSchema.ValueType())
			if err != nil {
				t.Fatal(err)
			}
			var fields map[string]tftypes.Value
			if err := result.As(&fields); err != nil {
				t.Fatal(err)
			}
			var got string
			if err := fields["value"].As(&got); err != nil || fields["value"].IsNull() || got != tc.wantValue {
				t.Fatal("expected the computed secret value")
			}
		})
	}
}

func TestOpenEphemeralSecrets(t *testing.T) {
	const dummy = "synthetic-secret-value"
	for _, tc := range []struct {
		name, query, body, wantDetail string
		status                        int
		inputs                        map[string]any
		want                          map[string]string
	}{
		{
			name: "explicit scope", query: "config=dev&project=example", status: http.StatusOK,
			inputs: map[string]any{"project": "example", "config": "dev"},
			body:   `{"CLIENT_ID":"demo-id","CLIENT_SECRET":"synthetic-secret-value","EMPTY":""}`,
			want:   map[string]string{"CLIENT_ID": "demo-id", "CLIENT_SECRET": dummy, "EMPTY": ""},
		},
		{name: "config token defaults and empty map", body: `{}`, status: http.StatusOK, want: map[string]string{}},
		{
			name: "API error hides response", body: `{"messages":["synthetic-secret-value"]}`, status: http.StatusForbidden,
			wantDetail: "Doppler returned HTTP 403. Check that the configured identity can read the requested secrets.",
		},
		{
			name: "invalid success response", body: `["synthetic-secret-value"]`, status: http.StatusOK,
			wantDetail: "Doppler returned HTTP 200. The Doppler API response could not be read or decoded.",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				token, _, _ := r.BasicAuth()
				if r.Method != http.MethodGet || r.URL.Path != "/v3/configs/config/secrets/download" ||
					r.URL.Query().Encode() != tc.query || token != "test-token" {
					t.Error("unexpected Doppler request")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = fmt.Fprint(w, tc.body)
			}))
			defer server.Close()

			ctx := t.Context()
			provider, secretSchema := configureEphemeralProvider(t, ctx, server.URL, ephemeralSecrets)
			config := protocolConfig(t, secretSchema, tc.inputs)
			opened, err := provider.OpenEphemeralResource(ctx, &tfprotov5.OpenEphemeralResourceRequest{TypeName: ephemeralSecrets, Config: &config})
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantDetail != "" {
				if opened.Result != nil || len(opened.Diagnostics) != 1 || opened.Diagnostics[0].Detail != tc.wantDetail {
					t.Fatal("expected an error describing the failure without response contents")
				}
				return
			}
			if len(opened.Diagnostics) != 0 || opened.Result == nil {
				t.Fatal("expected a result with no diagnostics")
			}
			result, err := opened.Result.Unmarshal(secretSchema.ValueType())
			if err != nil {
				t.Fatal(err)
			}
			var fields map[string]tftypes.Value
			if err := result.As(&fields); err != nil {
				t.Fatal(err)
			}
			var values map[string]tftypes.Value
			if err := fields["map"].As(&values); err != nil || fields["map"].IsNull() {
				t.Fatal("expected a non-null map")
			}
			got := make(map[string]string, len(values))
			for name, value := range values {
				var contents string
				if err := value.As(&contents); err != nil {
					t.Fatal(err)
				}
				got[name] = contents
			}
			if !maps.Equal(got, tc.want) {
				t.Fatal("unexpected bulk secret result")
			}
		})
	}
}

func TestReadSecretDiagnosticOmitsTransportURL(t *testing.T) {
	err := &APIError{Err: &url.Error{Op: "Get", URL: "https://user:synthetic-secret-value@example.test", Err: fmt.Errorf("connection refused")}}
	diagnostics := readSecretDiagnostic(err)
	if len(diagnostics) != 1 || diagnostics[0].Detail != "Unable to contact the Doppler API. Check connectivity and the configured API host." {
		t.Fatal("expected a connection error without the request URL")
	}
}

func configureEphemeralProvider(t *testing.T, ctx context.Context, host, resourceName string) (tfprotov5.ProviderServer, *tfprotov5.Schema) {
	t.Helper()
	for _, env := range []string{"DOPPLER_OIDC_IDENTITY", "DOPPLER_OIDC_TOKEN", "DOPPLER_OIDC_TOKEN_FILE"} {
		t.Setenv(env, "")
	}
	provider := NewProviderServer()
	schema, err := provider.GetProviderSchema(ctx, &tfprotov5.GetProviderSchemaRequest{})
	if err != nil {
		t.Fatal(err)
	}
	config := protocolConfig(t, schema.Provider, map[string]any{"host": host, "doppler_token": "test-token"})
	configured, err := provider.ConfigureProvider(ctx, &tfprotov5.ConfigureProviderRequest{Config: &config})
	if err != nil || len(configured.Diagnostics) != 0 {
		t.Fatalf("configure provider: %v, %+v", err, configured)
	}
	secretSchema := schema.EphemeralResourceSchemas[resourceName]
	if secretSchema == nil {
		t.Fatalf("provider did not advertise %s", resourceName)
	}
	return provider, secretSchema
}

func protocolConfig(t *testing.T, schema *tfprotov5.Schema, values map[string]any) tfprotov5.DynamicValue {
	t.Helper()
	typ := schema.ValueType().(tftypes.Object)
	fields := make(map[string]tftypes.Value, len(typ.AttributeTypes))
	for name, attrType := range typ.AttributeTypes {
		if value, ok := values[name]; ok {
			fields[name] = tftypes.NewValue(attrType, value)
		} else {
			fields[name] = tftypes.NewValue(attrType, nil)
		}
	}
	config, err := tfprotov5.NewDynamicValue(typ, tftypes.NewValue(typ, fields))
	if err != nil {
		t.Fatal(err)
	}
	return config
}
