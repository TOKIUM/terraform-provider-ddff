package provider_test

import (
	"bytes"
	"io"
	"log"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/TOKIUM/terraform-provider-ddff/internal/provider"
)

type attrs map[string]any

func TestAuthentication(t *testing.T) {
	keys := func(api, app string) http.Header {
		return http.Header{"Dd-Api-Key": {api}, "Dd-Application-Key": {app}}
	}
	bearer := func(token string) http.Header {
		return http.Header{"Authorization": {"Bearer " + token}}
	}

	tests := map[string]struct {
		block attrs
		env   map[string]string
		want  http.Header
	}{
		"keys from the block": {
			block: attrs{"api_key": "block-api", "app_key": "block-app"},
			want:  keys("block-api", "block-app"),
		},
		"keys from DD_*": {
			env: map[string]string{
				"DD_API_KEY": "dd-api", "DD_APP_KEY": "dd-app",
				"DATADOG_API_KEY": "datadog-api", "DATADOG_APP_KEY": "datadog-app",
			},
			want: keys("dd-api", "dd-app"),
		},
		"keys from DATADOG_*": {
			env:  map[string]string{"DATADOG_API_KEY": "datadog-api", "DATADOG_APP_KEY": "datadog-app"},
			want: keys("datadog-api", "datadog-app"),
		},
		"bearer token from the block": {
			block: attrs{"bearer_token": "block-token"},
			want:  bearer("block-token"),
		},
		"bearer token from DD_BEARER_TOKEN": {
			env:  map[string]string{"DD_BEARER_TOKEN": "dd-token", "DATADOG_BEARER_TOKEN": "datadog-token"},
			want: bearer("dd-token"),
		},
		"bearer token from DATADOG_BEARER_TOKEN": {
			env:  map[string]string{"DATADOG_BEARER_TOKEN": "datadog-token"},
			want: bearer("datadog-token"),
		},
		"block bearer token wins over everything else": {
			block: attrs{"bearer_token": "block-token", "api_key": "block-api", "app_key": "block-app"},
			env:   map[string]string{"DD_BEARER_TOKEN": "dd-token", "DD_API_KEY": "dd-api", "DD_APP_KEY": "dd-app"},
			want:  bearer("block-token"),
		},
		"block bearer token wins over unknown keys": {
			block: attrs{"bearer_token": "block-token", "api_key": tftypes.UnknownValue, "app_key": tftypes.UnknownValue},
			want:  bearer("block-token"),
		},
		"environment bearer token wins over environment keys": {
			env:  map[string]string{"DATADOG_BEARER_TOKEN": "datadog-token", "DD_API_KEY": "dd-api", "DD_APP_KEY": "dd-app"},
			want: bearer("datadog-token"),
		},
		"block keys win over environment bearer token": {
			block: attrs{"api_key": "block-api", "app_key": "block-app"},
			env:   map[string]string{"DD_BEARER_TOKEN": "dd-token"},
			want:  keys("block-api", "block-app"),
		},
		"one block key is enough to ignore environment bearer token": {
			block: attrs{"app_key": "block-app"},
			env:   map[string]string{"DD_BEARER_TOKEN": "dd-token", "DD_API_KEY": "dd-api"},
			want:  keys("dd-api", "block-app"),
		},
		"unknown block key is enough to ignore environment bearer token": {
			block: attrs{"api_key": tftypes.UnknownValue},
			env:   map[string]string{"DD_BEARER_TOKEN": "dd-token", "DD_API_KEY": "dd-api", "DD_APP_KEY": "dd-app"},
			want:  keys("dd-api", "dd-app"),
		},
		"empty block bearer token ignores environment bearer token": {
			block: attrs{"bearer_token": ""},
			env:   map[string]string{"DD_BEARER_TOKEN": "dd-token", "DD_API_KEY": "dd-api", "DD_APP_KEY": "dd-app"},
			want:  keys("dd-api", "dd-app"),
		},
		"empty block keys count as unset": {
			block: attrs{"api_key": "", "app_key": ""},
			env:   map[string]string{"DD_BEARER_TOKEN": "dd-token"},
			want:  bearer("dd-token"),
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			api := newFakeAPI(t)
			setEnv(t, tt.env)

			p := newTestProvider(t)
			requireNoErrors(t, p.configure(t, api, tt.block))
			requireNoErrors(t, p.readEnvironment(t))

			got := http.Header{}
			for _, h := range []string{"Authorization", "Dd-Api-Key", "Dd-Application-Key"} {
				if v, ok := api.lastHeader[h]; ok {
					got[h] = v
				}
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("credential headers = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestConfigureRejectsUnusableCredentials(t *testing.T) {
	tests := map[string]struct {
		block       attrs
		env         map[string]string
		wantSummary string
		wantDetail  []string
	}{
		"nothing set": {
			wantSummary: "Missing Datadog credentials",
			wantDetail:  []string{"DD_BEARER_TOKEN", "DD_API_KEY", "DD_APP_KEY"},
		},
		"empty block bearer token with only an environment bearer token": {
			block:       attrs{"bearer_token": ""},
			env:         map[string]string{"DD_BEARER_TOKEN": "dd-token"},
			wantSummary: "Missing Datadog credentials",
			wantDetail:  []string{"ignored", "empty string", "leave those attributes out"},
		},
		"unknown block keys with only an environment bearer token": {
			block:       attrs{"api_key": tftypes.UnknownValue, "app_key": tftypes.UnknownValue},
			env:         map[string]string{"DD_BEARER_TOKEN": "dd-token"},
			wantSummary: "Missing Datadog credentials",
			wantDetail:  []string{"ignored", "not known until apply", "leave those attributes out"},
		},
		"only the API key": {
			env:         map[string]string{"DD_API_KEY": "dd-api"},
			wantSummary: "Missing Datadog application key",
			wantDetail:  []string{"DD_APP_KEY"},
		},
		"only the application key": {
			env:         map[string]string{"DD_APP_KEY": "dd-app"},
			wantSummary: "Missing Datadog API key",
			wantDetail:  []string{"DD_API_KEY"},
		},
		"block API key is not completed by an environment bearer token": {
			block:       attrs{"api_key": "block-api"},
			env:         map[string]string{"DD_BEARER_TOKEN": "dd-token"},
			wantSummary: "Missing Datadog application key",
			wantDetail:  []string{"DD_APP_KEY"},
		},
		"unknown bearer token does not fall back to the environment": {
			block:       attrs{"bearer_token": tftypes.UnknownValue},
			env:         map[string]string{"DD_BEARER_TOKEN": "dd-token", "DD_API_KEY": "dd-api", "DD_APP_KEY": "dd-app"},
			wantSummary: "Unknown Datadog bearer token",
			wantDetail:  []string{"bearer_token"},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			api := newFakeAPI(t)
			setEnv(t, tt.env)

			diags := newTestProvider(t).configure(t, api, tt.block)
			if len(diags) != 1 {
				t.Fatalf("got %d diagnostics, want 1: %s", len(diags), formatDiags(diags))
			}
			if diags[0].Severity != tfprotov6.DiagnosticSeverityError || diags[0].Summary != tt.wantSummary {
				t.Errorf("got %s, want error %q", formatDiags(diags), tt.wantSummary)
			}
			for _, want := range tt.wantDetail {
				if !strings.Contains(diags[0].Detail, want) {
					t.Errorf("detail %q does not mention %q", diags[0].Detail, want)
				}
			}
		})
	}
}

func TestDebugLogRedactsCredentials(t *testing.T) {
	tests := map[string]struct {
		block      attrs
		env        map[string]string
		wantHeader string
		secrets    []string
	}{
		"bearer token": {
			block:      attrs{"bearer_token": "secret+token/with.symbols=="},
			wantHeader: "Authorization: Bearer REDACTED\r\n",
			secrets:    []string{"secret+token/with.symbols=="},
		},
		"bearer token with a trailing space": {
			env:        map[string]string{"DD_BEARER_TOKEN": "secret-token "},
			wantHeader: "Authorization: Bearer REDACTED\r\n",
			secrets:    []string{"secret-token"},
		},
		"bearer token with a trailing tab": {
			env:        map[string]string{"DD_BEARER_TOKEN": "secret-token\t"},
			wantHeader: "Authorization: Bearer REDACTED\r\n",
			secrets:    []string{"secret-token"},
		},
		"blank bearer token leaves the log intact": {
			env:        map[string]string{"DD_BEARER_TOKEN": " "},
			wantHeader: "Authorization: Bearer\r\n",
		},
		"keys": {
			block:      attrs{"api_key": "secret-api", "app_key": "secret-app"},
			wantHeader: "Dd-Api-Key: REDACTED\r\n",
			secrets:    []string{"secret-api", "secret-app"},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			api := newFakeAPI(t)
			setEnv(t, tt.env)
			t.Setenv("DDFF_DEBUG", "1")
			var logs bytes.Buffer
			original := log.Writer()
			log.SetOutput(&logs)
			t.Cleanup(func() { log.SetOutput(original) })

			p := newTestProvider(t)
			requireNoErrors(t, p.configure(t, api, tt.block))
			requireNoErrors(t, p.readEnvironment(t))

			got := logs.String()
			if !strings.Contains(got, "GET /api/v2/feature-flags/environments") || !strings.Contains(got, tt.wantHeader) {
				t.Fatalf("request with header %q was not logged:\n%s", tt.wantHeader, got)
			}
			for _, secret := range tt.secrets {
				if strings.Contains(got, secret) {
					t.Errorf("log contains %q:\n%s", secret, got)
				}
			}
		})
	}
}

// setEnv sets env and clears every other variable the provider reads, so that
// credentials in the developer's shell never affect a test.
func setEnv(t *testing.T, env map[string]string) {
	t.Helper()
	for _, name := range []string{
		"DD_API_KEY", "DATADOG_API_KEY",
		"DD_APP_KEY", "DATADOG_APP_KEY",
		"DD_BEARER_TOKEN", "DATADOG_BEARER_TOKEN",
		"DD_HOST", "DATADOG_HOST",
		"DDFF_DEBUG",
	} {
		t.Setenv(name, env[name])
	}
}

type fakeAPI struct {
	*httptest.Server
	lastHeader http.Header
}

func newFakeAPI(t *testing.T) *fakeAPI {
	t.Helper()
	api := &fakeAPI{}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v2/feature-flags/environments", func(w http.ResponseWriter, r *http.Request) {
		api.lastHeader = r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[{"id":"11111111-2222-3333-4444-555555555555","type":"environments","attributes":{"name":"Production","queries":["env:production"]}}]}`)
	})
	api.Server = httptest.NewServer(mux)
	t.Cleanup(api.Close)
	return api
}

type testProvider struct {
	server tfprotov6.ProviderServer
	schema *tfprotov6.GetProviderSchemaResponse
}

func newTestProvider(t *testing.T) testProvider {
	t.Helper()
	server, err := providerserver.NewProtocol6WithError(provider.New("test")())()
	if err != nil {
		t.Fatal(err)
	}
	schema, err := server.GetProviderSchema(t.Context(), &tfprotov6.GetProviderSchemaRequest{})
	if err != nil {
		t.Fatal(err)
	}
	requireNoErrors(t, schema.Diagnostics)
	return testProvider{server: server, schema: schema}
}

func (p testProvider) configure(t *testing.T, api *fakeAPI, block attrs) []*tfprotov6.Diagnostic {
	t.Helper()
	config := attrs{"api_url": api.URL}
	maps.Copy(config, block)
	resp, err := p.server.ConfigureProvider(t.Context(), &tfprotov6.ConfigureProviderRequest{
		Config: dynamicValue(t, p.schema.Provider, config),
	})
	if err != nil {
		t.Fatal(err)
	}
	return resp.Diagnostics
}

func (p testProvider) readEnvironment(t *testing.T) []*tfprotov6.Diagnostic {
	t.Helper()
	resp, err := p.server.ReadDataSource(t.Context(), &tfprotov6.ReadDataSourceRequest{
		TypeName: "ddff_environment",
		Config:   dynamicValue(t, p.schema.DataSourceSchemas["ddff_environment"], attrs{"name": "Production"}),
	})
	if err != nil {
		t.Fatal(err)
	}
	return resp.Diagnostics
}

func dynamicValue(t *testing.T, schema *tfprotov6.Schema, set attrs) *tfprotov6.DynamicValue {
	t.Helper()
	objectType := schema.ValueType().(tftypes.Object)
	values := map[string]tftypes.Value{}
	for name, attrType := range objectType.AttributeTypes {
		values[name] = tftypes.NewValue(attrType, set[name])
	}
	dv, err := tfprotov6.NewDynamicValue(objectType, tftypes.NewValue(objectType, values))
	if err != nil {
		t.Fatal(err)
	}
	return &dv
}

func requireNoErrors(t *testing.T, diags []*tfprotov6.Diagnostic) {
	t.Helper()
	if len(diags) > 0 {
		t.Fatalf("unexpected diagnostics: %s", formatDiags(diags))
	}
}

func formatDiags(diags []*tfprotov6.Diagnostic) string {
	var b strings.Builder
	for _, d := range diags {
		b.WriteString(d.Severity.String() + ": " + d.Summary + ": " + d.Detail + "\n")
	}
	return b.String()
}
