package provider_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/TokenFlux/TokenRouter/internal/billing"
	"github.com/TokenFlux/TokenRouter/internal/egress"
	"github.com/TokenFlux/TokenRouter/internal/identity"
	identityhttp "github.com/TokenFlux/TokenRouter/internal/identity/httpapi"
	providercore "github.com/TokenFlux/TokenRouter/internal/provider"
	providerhttp "github.com/TokenFlux/TokenRouter/internal/provider/httpapi"
	provideradapter "github.com/TokenFlux/TokenRouter/internal/provider/provider"
	"github.com/TokenFlux/TokenRouter/internal/routing/capability"
)

// upstreamUsageContractTest exercises the administrator batch upstream-usage
// contract of v0.9.2 behind the real administrator authentication middleware.
// It records the observable request/response pairs, including per-provider
// failure codes, the removed legacy path, and the non-administrator boundary.
// The recorded samples contain no credentials.

// contractUserRepo supplies the two accounts used by administrator
// authentication. Only current-account lookup is implemented; every other
// repository operation panics through the nil embedded interface, so an
// unexpected authentication dependency fails the test instead of silently
// succeeding.
type contractUserRepo struct {
	identity.UserRepository                          // nil; unsupported operations panic
	users                   map[int64]*identity.User // configured accounts keyed by ID
}

// contractCase records one sanitized request/response observation.
type contractCase struct {
	Name          string `json:"name"`           // stable case identifier
	Method        string `json:"method"`         // observed HTTP method
	Path          string `json:"path"`           // observed request path
	Credential    string `json:"credential"`     // non-secret credential class
	RequestBody   any    `json:"request_body"`   // parsed request body when present
	Status        int    `json:"status"`         // observed HTTP status
	Reason        string `json:"reason"`         // top-level reason code when present
	Code          string `json:"code"`           // top-level string code when present
	ResponseBody  any    `json:"response_body"`  // parsed response envelope
	ErrorMessage  string `json:"error_message"`  // top-level message when present
	AssertionNote string `json:"assertion_note"` // what this sample proves
}

// contractSampleFixture bundles the router, credentials, and aggregation used
// to collect sanitized contract observations.
type contractSampleFixture struct {
	router     *gin.Engine
	adminToken string
	userToken  string
	cases      []contractCase
}

// GetByID returns a configured account copy or ErrUserNotFound.
func (r *contractUserRepo) GetByID(_ context.Context, id int64) (*identity.User, error) {
	user := r.users[id]
	if user == nil {
		return nil, identity.ErrUserNotFound
	}
	copy := *user
	return &copy, nil
}

// GetUserAvatar reports no stored avatar for the fixture accounts, matching
// accounts that never uploaded one during administrator authentication.
func (r *contractUserRepo) GetUserAvatar(context.Context, int64) (*identity.UserAvatar, error) {
	return nil, nil
}

// newContractSampleFixture builds the production usage handler behind the real
// administrator middleware with a fixed upstream response body.
func newContractSampleFixture(t *testing.T) *contractSampleFixture {
	t.Helper()
	gin.SetMode(gin.TestMode)
	providers := map[int64]*providercore.Record{
		7: {
			ID: 7, Platform: capability.PlatformOpenAI, Type: capability.ProviderTypeAPIKey,
			Status: providercore.StatusActive, Concurrency: 1,
			Credentials: map[string]any{"api_key": "sk-contract-secret", "base_url": "http://upstream.example"},
		},
		8: nil, // absent provider exercises the missing-identity failure
		9: {
			ID: 9, Platform: capability.PlatformOpenAI, Type: capability.ProviderTypeAPIKey,
			Status: providercore.StatusDisabled, Concurrency: 1,
			Credentials: map[string]any{"api_key": "sk-contract-secret", "base_url": "http://upstream.example"},
		},
	}
	delete(providers, 8)
	repo := &upstreamUsageHandlerRepo{providers: providers}
	options := provideradapter.UsageHTTPOptions{
		Available: true,
		Policy:    egress.UsageURLPolicy{Configured: true, AllowInsecureHTTP: true},
		Do:        (&upstreamUsageHandlerHTTP{body: `{"isValid":true,"mode":"unrestricted","unit":"USD","planName":"payg","remaining":12.5,"balance":12.5}`}).DoWithTLS,
	}
	usage := providercore.NewUpstreamUsageService(repo, provideradapter.NewUpstreamUsageHTTPExecution(options), providercore.UpstreamUsageOptions{})
	handler := providerhttp.NewUpstreamUsageHandler(usage, nil)

	admin := &identity.User{ID: 1, Email: "contract-admin@example.invalid", Role: identity.RoleAdmin, Status: billing.StatusActive, TokenVersion: 1, Concurrency: 1}
	member := &identity.User{ID: 2, Email: "contract-user@example.invalid", Role: identity.RoleUser, Status: billing.StatusActive, TokenVersion: 1, Concurrency: 1}
	session := identity.NewSessionService(identity.SessionOptions{Secret: "contract-test-secret", AccessTokenExpireMinutes: 60}, nil, nil, nil, nil)
	users := identity.NewUserService(&contractUserRepo{users: map[int64]*identity.User{1: admin, 2: member}}, nil, nil, nil, nil)
	adminToken, err := session.GenerateToken(context.Background(), admin)
	require.NoError(t, err)
	userToken, err := session.GenerateToken(context.Background(), member)
	require.NoError(t, err)

	router := gin.New()
	group := router.Group("/api/v1/admin")
	group.Use(identityhttp.AdminAuth(session, users, nil, nil))
	group.POST("/providers/:id/upstream-usage/query", handler.QueryUpstreamUsage)
	group.POST("/providers/upstream-usage/query/batch", handler.QueryBatchUpstreamUsage)
	return &contractSampleFixture{router: router, adminToken: adminToken, userToken: userToken}
}

// do records one sanitized request/response observation.
func (f *contractSampleFixture) do(t *testing.T, name, method, path, credential, token, body string, note string) contractCase {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	switch credential {
	case "admin_jwt":
		req.Header.Set("Authorization", "Bearer "+token)
	case "member_jwt":
		req.Header.Set("Authorization", "Bearer "+token)
	}
	recorder := httptest.NewRecorder()
	f.router.ServeHTTP(recorder, req)

	observed := contractCase{
		Name: name, Method: method, Path: path, Credential: credential,
		Status: recorder.Code, AssertionNote: note,
	}
	if body != "" {
		var requestBody any
		require.NoError(t, json.Unmarshal([]byte(body), &requestBody))
		observed.RequestBody = requestBody
	}
	var envelope map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &envelope); err == nil {
		observed.ResponseBody = envelope
		if reason, ok := envelope["reason"].(string); ok {
			observed.Reason = reason
		}
		if code, ok := envelope["code"].(string); ok {
			observed.Code = code
		}
		if message, ok := envelope["message"].(string); ok {
			observed.ErrorMessage = message
		}
	}
	require.NotContains(t, recorder.Body.String(), "sk-contract-secret", "responses must not expose provider credentials")
	f.cases = append(f.cases, observed)
	return observed
}

// writeSanitizedSamples writes collected observations when an output directory
// is configured for the evidence run.
func (f *contractSampleFixture) writeSanitizedSamples(t *testing.T) {
	t.Helper()
	dir := os.Getenv("TR092_CONTRACT_OUT")
	if dir == "" {
		return
	}
	payload, err := json.MarshalIndent(f.cases, "", "  ")
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "upstream_usage_contract_samples.json"), payload, 0o644))
}

// responseData extracts the "data" object from one recorded response envelope.
// It fails the test when the gateway does not return a JSON object envelope.
func responseData(t *testing.T, observed contractCase) map[string]any {
	t.Helper()
	envelope, ok := observed.ResponseBody.(map[string]any)
	require.True(t, ok, "response body must be a JSON object")
	data, ok := envelope["data"].(map[string]any)
	require.True(t, ok, "response envelope must carry a data object")
	return data
}

// nestedObject extracts one JSON object member and fails the test when the
// member is missing or is not an object.
func nestedObject(t *testing.T, parent map[string]any, key string) map[string]any {
	t.Helper()
	child, ok := parent[key].(map[string]any)
	require.Truef(t, ok, "%q must be a JSON object", key)
	return child
}

// TestUpstreamUsageBatchContractV092 pins the administrator batch usage
// contract: successful and partially failing batches, stable per-provider error
// codes, validation limits, administrator-only access, and the retired legacy
// path remaining absent.
func TestUpstreamUsageBatchContractV092(t *testing.T) {
	f := newContractSampleFixture(t)

	t.Run("batch_success", func(t *testing.T) {
		observed := f.do(t, "batch_success", http.MethodPost, "/api/v1/admin/providers/upstream-usage/query/batch", "admin_jwt", f.adminToken, `{"provider_ids":[7]}`, "administrator batch query returns normalized usage")
		require.Equal(t, http.StatusOK, observed.Status)
		data := responseData(t, observed)
		require.Contains(t, nestedObject(t, data, "usage"), "7")
		require.Empty(t, nestedObject(t, data, "errors"))
	})

	t.Run("batch_partial_failure", func(t *testing.T) {
		observed := f.do(t, "batch_partial_failure", http.MethodPost, "/api/v1/admin/providers/upstream-usage/query/batch", "admin_jwt", f.adminToken, `{"provider_ids":[7,8]}`, "missing provider surfaces a per-provider error beside the successful entry")
		require.Equal(t, http.StatusOK, observed.Status)
		data := responseData(t, observed)
		require.Contains(t, nestedObject(t, data, "usage"), "7")
		failure := nestedObject(t, nestedObject(t, data, "errors"), "8")
		require.Equal(t, "UPSTREAM_USAGE_PROVIDER_INVALID", failure["code"])
	})

	t.Run("batch_disabled_provider", func(t *testing.T) {
		observed := f.do(t, "batch_disabled_provider", http.MethodPost, "/api/v1/admin/providers/upstream-usage/query/batch", "admin_jwt", f.adminToken, `{"provider_ids":[9]}`, "disabled provider keeps its structured item error without failing the batch")
		require.Equal(t, http.StatusOK, observed.Status)
		data := responseData(t, observed)
		failure := nestedObject(t, nestedObject(t, data, "errors"), "9")
		require.Equal(t, "UPSTREAM_USAGE_PROVIDER_DISABLED", failure["code"])
		require.EqualValues(t, http.StatusUnprocessableEntity, failure["status"])
		require.NotContains(t, nestedObject(t, data, "usage"), "9")
	})

	t.Run("batch_invalid_empty", func(t *testing.T) {
		observed := f.do(t, "batch_invalid_empty", http.MethodPost, "/api/v1/admin/providers/upstream-usage/query/batch", "admin_jwt", f.adminToken, `{"provider_ids":[]}`, "empty selection is rejected before dispatch")
		require.Equal(t, http.StatusBadRequest, observed.Status)
		require.Equal(t, "UPSTREAM_USAGE_BATCH_INVALID", observed.Reason)
	})

	t.Run("batch_invalid_nonpositive", func(t *testing.T) {
		observed := f.do(t, "batch_invalid_nonpositive", http.MethodPost, "/api/v1/admin/providers/upstream-usage/query/batch", "admin_jwt", f.adminToken, `{"provider_ids":[0]}`, "nonpositive identifier is rejected before dispatch")
		require.Equal(t, http.StatusBadRequest, observed.Status)
		require.Equal(t, "UPSTREAM_USAGE_BATCH_INVALID", observed.Reason)
	})

	t.Run("batch_too_large", func(t *testing.T) {
		ids := make([]string, 0, 101)
		for i := 1; i <= 101; i++ {
			ids = append(ids, strconv.Itoa(i))
		}
		observed := f.do(t, "batch_too_large", http.MethodPost, "/api/v1/admin/providers/upstream-usage/query/batch", "admin_jwt", f.adminToken, `{"provider_ids":[`+strings.Join(ids, ",")+`]}`, "the one-hundred identifier ceiling is retained")
		require.Equal(t, http.StatusBadRequest, observed.Status)
		require.Equal(t, "UPSTREAM_USAGE_BATCH_TOO_LARGE", observed.Reason)
	})

	t.Run("single_provider_success", func(t *testing.T) {
		observed := f.do(t, "single_provider_success", http.MethodPost, "/api/v1/admin/providers/7/upstream-usage/query", "admin_jwt", f.adminToken, "", "single-provider query remains normalized and credential-free")
		require.Equal(t, http.StatusOK, observed.Status)
		data := responseData(t, observed)
		require.EqualValues(t, 7, data["provider_id"])
	})

	t.Run("non_admin_forbidden", func(t *testing.T) {
		observed := f.do(t, "non_admin_forbidden", http.MethodPost, "/api/v1/admin/providers/upstream-usage/query/batch", "member_jwt", f.userToken, `{"provider_ids":[7]}`, "a non-administrator account cannot reach the batch handler")
		require.Equal(t, http.StatusForbidden, observed.Status)
		require.Equal(t, "FORBIDDEN", observed.Code)
	})

	t.Run("unauthenticated", func(t *testing.T) {
		observed := f.do(t, "unauthenticated", http.MethodPost, "/api/v1/admin/providers/upstream-usage/query/batch", "none", "", `{"provider_ids":[7]}`, "missing administrator credentials are rejected")
		require.Equal(t, http.StatusUnauthorized, observed.Status)
		require.Equal(t, "UNAUTHORIZED", observed.Code)
	})

	t.Run("legacy_path_removed", func(t *testing.T) {
		observed := f.do(t, "legacy_path_removed", http.MethodPost, "/api/v1/admin/accounts/upstream-usage/query/batch", "admin_jwt", f.adminToken, `{"provider_ids":[7]}`, "the retired accounts path stays absent; no alias is mounted")
		require.Equal(t, http.StatusNotFound, observed.Status)
	})

	f.writeSanitizedSamples(t)
}
