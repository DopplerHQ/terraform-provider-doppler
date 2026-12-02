package doppler

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tfprotov5"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestOpenEphemeralSecret(t *testing.T) {
	const dummy = "synthetic-secret-value"
	for _, env := range []string{"DOPPLER_OIDC_IDENTITY", "DOPPLER_OIDC_TOKEN", "DOPPLER_OIDC_TOKEN_FILE"} {
		t.Setenv(env, "")
	}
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
			provider := NewProviderServer()
			schema, err := provider.GetProviderSchema(ctx, &tfprotov5.GetProviderSchemaRequest{})
			if err != nil {
				t.Fatal(err)
			}
			config := protocolConfig(t, schema.Provider, map[string]string{"host": server.URL, "doppler_token": "test-token"})
			configured, err := provider.ConfigureProvider(ctx, &tfprotov5.ConfigureProviderRequest{Config: &config})
			if err != nil || len(configured.Diagnostics) != 0 {
				t.Fatalf("configure provider: %v, %+v", err, configured)
			}

			secretSchema := schema.EphemeralResourceSchemas[ephemeralSecret]
			if secretSchema == nil {
				t.Fatal("provider did not advertise the ephemeral secret schema")
			}
			config = protocolConfig(t, secretSchema, map[string]string{"project": "example", "config": "dev", "name": "SECRET"})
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

func protocolConfig(t *testing.T, schema *tfprotov5.Schema, values map[string]string) tfprotov5.DynamicValue {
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
