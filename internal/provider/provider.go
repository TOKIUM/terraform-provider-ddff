package provider

import (
	"bytes"
	"context"
	"io"
	"log"
	"net/url"
	"os"
	"strings"
	"sync"

	"github.com/DataDog/datadog-api-client-go/v2/api/datadog"
	"github.com/DataDog/datadog-api-client-go/v2/api/datadogV2"
	"github.com/google/uuid"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/provider/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

var _ provider.Provider = (*ddffProvider)(nil)

type ddffProvider struct {
	version string
}

func New(version string) func() provider.Provider {
	return func() provider.Provider {
		return &ddffProvider{version: version}
	}
}

func (p *ddffProvider) Metadata(_ context.Context, _ provider.MetadataRequest, resp *provider.MetadataResponse) {
	resp.TypeName = "ddff"
	resp.Version = p.version
}

func (p *ddffProvider) Schema(_ context.Context, _ provider.SchemaRequest, resp *provider.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Manages Datadog Feature Flags resources. Authenticate with either a bearer token or an API key and application key pair. Credentials and the API URL are read from the provider configuration first, then from `DD_*` environment variables (e.g. `DD_API_KEY`), then from `DATADOG_*` environment variables (e.g. `DATADOG_API_KEY`). The naming and precedence match the official `DataDog/datadog` Terraform provider.",
		Attributes: map[string]schema.Attribute{
			"api_key": schema.StringAttribute{
				MarkdownDescription: "Datadog API key. Falls back to `DD_API_KEY`, then `DATADOG_API_KEY`.",
				Optional:            true,
				Sensitive:           true,
			},
			"app_key": schema.StringAttribute{
				MarkdownDescription: "Datadog application key. Falls back to `DD_APP_KEY`, then `DATADOG_APP_KEY`.",
				Optional:            true,
				Sensitive:           true,
			},
			"bearer_token": schema.StringAttribute{
				MarkdownDescription: "Datadog access token sent in the `Authorization: Bearer <token>` header, such as a short-lived token obtained through workload identity federation. Takes precedence over `api_key` and `app_key`, which are not sent when a bearer token is used. Falls back to `DD_BEARER_TOKEN`, then `DATADOG_BEARER_TOKEN`, but only when the provider configuration sets none of `bearer_token`, `api_key`, and `app_key`. An empty `bearer_token` disables this fallback, whereas an empty `api_key` or `app_key` counts as unset.",
				Optional:            true,
				Sensitive:           true,
			},
			"api_url": schema.StringAttribute{
				MarkdownDescription: "Full Datadog API URL (e.g. `https://api.datadoghq.com`, `https://api.datadoghq.eu`, `https://api.us3.datadoghq.com`). Must include both protocol and host. Falls back to `DD_HOST`, then `DATADOG_HOST`. When unset the Datadog SDK default (`https://api.datadoghq.com`) is used.",
				Optional:            true,
			},
		},
	}
}

type providerModel struct {
	APIKey      types.String `tfsdk:"api_key"`
	AppKey      types.String `tfsdk:"app_key"`
	BearerToken types.String `tfsdk:"bearer_token"`
	APIURL      types.String `tfsdk:"api_url"`
}

// Clients holds the Datadog SDK clients and the credentials needed to
// build an authenticated context per request. We deliberately do NOT
// capture the configure-time context here: that context is canceled once
// Configure returns, so each CRUD call rebuilds the DD context from its
// own request-scoped ctx.
type Clients struct {
	APIKey       string
	AppKey       string
	BearerToken  string
	APIURL       string
	FeatureFlags *datadogV2.FeatureFlagsApi

	// envMu serialises writes to the same environment across concurrent
	// resource calls in this provider process. The Datadog allocations
	// API returns a transient 409 Conflict when two (flag, env) writes
	// reach it simultaneously for the same env_id; the mutex keeps
	// terraform apply deterministic at the default parallelism of 10.
	envMu sync.Map // map[uuid.UUID]*sync.Mutex
}

// LockEnv acquires the per-environment mutex for envID and returns a
// release function suitable for `defer`. Callers that mutate
// (flag, env)-scoped resources (allocation_set, feature_flag_environment)
// should hold the lock for the duration of the API write to avoid the
// concurrent-write 409 described on envMu.
func (c *Clients) LockEnv(envID uuid.UUID) func() {
	raw, _ := c.envMu.LoadOrStore(envID, &sync.Mutex{})
	mu := raw.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// Context returns ctx augmented with the Datadog credentials and
// (optionally) the alternate server URL so the generated SDK picks them up.
//
// When APIURL is set, we override the SDK's default server URL using the
// same ContextServerIndex + ContextServerVariables pattern that the
// official DataDog/terraform-provider-datadog uses. The URL must already
// have been validated at Configure time.
func (c *Clients) Context(ctx context.Context) context.Context {
	if c.BearerToken != "" {
		ctx = context.WithValue(ctx, datadog.ContextAccessToken, c.BearerToken)
	} else {
		ctx = context.WithValue(ctx, datadog.ContextAPIKeys, map[string]datadog.APIKey{
			"apiKeyAuth": {Key: c.APIKey},
			"appKeyAuth": {Key: c.AppKey},
		})
	}
	if c.APIURL != "" {
		parsed, err := url.Parse(c.APIURL)
		if err == nil && parsed.Host != "" && parsed.Scheme != "" {
			ctx = context.WithValue(ctx, datadog.ContextServerIndex, 1)
			ctx = context.WithValue(ctx, datadog.ContextServerVariables, map[string]string{
				"name":     parsed.Host,
				"protocol": parsed.Scheme,
			})
		}
	}
	return ctx
}

func (p *ddffProvider) Configure(ctx context.Context, req provider.ConfigureRequest, resp *provider.ConfigureResponse) {
	var cfg providerModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() {
		return
	}

	if cfg.BearerToken.IsUnknown() {
		resp.Diagnostics.AddAttributeError(
			path.Root("bearer_token"),
			"Unknown Datadog bearer token",
			"The value of `bearer_token` is not known until apply, so the provider cannot authenticate. Use a value that is known at plan time, or leave the attribute out and set the `DD_BEARER_TOKEN` environment variable.",
		)
		return
	}

	apiKey := stringOrEnv(cfg.APIKey, "DD_API_KEY", "DATADOG_API_KEY")
	appKey := stringOrEnv(cfg.AppKey, "DD_APP_KEY", "DATADOG_APP_KEY")
	bearerToken := resolveBearerToken(cfg)
	apiURL := stringOrEnv(cfg.APIURL, "DD_HOST", "DATADOG_HOST")

	switch {
	case bearerToken != "":
	case apiKey == "" && appKey == "":
		resp.Diagnostics.AddError(
			"Missing Datadog credentials",
			"Set either a bearer token (the `bearer_token` provider attribute, the `DD_BEARER_TOKEN` environment variable, or `DATADOG_BEARER_TOKEN`), "+
				"or both an API key (`api_key`, `DD_API_KEY`, or `DATADOG_API_KEY`) and an application key (`app_key`, `DD_APP_KEY`, or `DATADOG_APP_KEY`). "+
				"The bearer token environment variables are ignored when the provider block sets `bearer_token`, even to an empty string, or sets `api_key` or `app_key` to a value that is not known until apply. To use them, leave those attributes out.",
		)
	case apiKey == "":
		resp.Diagnostics.AddError(
			"Missing Datadog API key",
			"Set the `api_key` provider attribute, the `DD_API_KEY` environment variable, or `DATADOG_API_KEY`.",
		)
	case appKey == "":
		resp.Diagnostics.AddError(
			"Missing Datadog application key",
			"Set the `app_key` provider attribute, the `DD_APP_KEY` environment variable, or `DATADOG_APP_KEY`.",
		)
	}
	if apiURL != "" {
		parsed, parseErr := url.Parse(apiURL)
		if parseErr != nil {
			resp.Diagnostics.AddError("Invalid api_url", parseErr.Error())
		} else if parsed.Host == "" || parsed.Scheme == "" {
			resp.Diagnostics.AddError("Invalid api_url", "missing protocol or host: "+apiURL)
		}
	}
	if resp.Diagnostics.HasError() {
		return
	}

	configuration := datadog.NewConfiguration()
	configuration.UserAgent = "terraform-provider-ddff/" + p.version
	// DDFF_DEBUG=1 enables verbose HTTP request/response logging in the
	// underlying Datadog SDK. Useful for debugging schema mismatches but
	// noisy enough to default off.
	if os.Getenv("DDFF_DEBUG") != "" {
		configuration.Debug = true
		// The SDK redacts API keys from its debug output but not access
		// tokens. It writes through the standard logger, so filter there.
		// net/http drops whitespace around header values, so the log holds
		// the trimmed token.
		if secret := strings.TrimSpace(bearerToken); secret != "" {
			log.SetOutput(redactingWriter{out: log.Writer(), secret: []byte(secret)})
		}
	}
	apiClient := datadog.NewAPIClient(configuration)

	clients := &Clients{
		APIKey:       apiKey,
		AppKey:       appKey,
		BearerToken:  bearerToken,
		APIURL:       apiURL,
		FeatureFlags: datadogV2.NewFeatureFlagsApi(apiClient),
	}
	resp.DataSourceData = clients
	resp.ResourceData = clients
}

func (p *ddffProvider) Resources(_ context.Context) []func() resource.Resource {
	return []func() resource.Resource{
		NewFeatureFlagResource,
		NewEnvironmentResource,
		NewFeatureFlagEnvironmentResource,
		NewAllocationSetResource,
	}
}

func (p *ddffProvider) DataSources(_ context.Context) []func() datasource.DataSource {
	return []func() datasource.DataSource{
		NewFeatureFlagDataSource,
		NewEnvironmentDataSource,
	}
}

func stringOrEnv(v types.String, envs ...string) string {
	if !v.IsNull() && !v.IsUnknown() && v.ValueString() != "" {
		return v.ValueString()
	}
	for _, env := range envs {
		if val := os.Getenv(env); val != "" {
			return val
		}
	}
	return ""
}

// resolveBearerToken reads the environment only when the provider block sets
// no credential of its own, so that DD_BEARER_TOKEN does not override keys
// written in the configuration. Like the official provider, it treats an
// explicit empty bearer_token as opting out of the environment.
func resolveBearerToken(cfg providerModel) string {
	isSet := func(v types.String) bool { return v.IsUnknown() || v.ValueString() != "" }
	if !cfg.BearerToken.IsNull() || isSet(cfg.APIKey) || isSet(cfg.AppKey) {
		return cfg.BearerToken.ValueString()
	}
	return stringOrEnv(cfg.BearerToken, "DD_BEARER_TOKEN", "DATADOG_BEARER_TOKEN")
}

// redactingWriter replaces secret in everything written to out. The standard
// logger issues one Write per message, so a secret never spans two writes.
type redactingWriter struct {
	out    io.Writer
	secret []byte
}

func (w redactingWriter) Write(p []byte) (int, error) {
	if _, err := w.out.Write(bytes.ReplaceAll(p, w.secret, []byte("REDACTED"))); err != nil {
		return 0, err
	}
	return len(p), nil
}
