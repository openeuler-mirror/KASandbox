package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/launchdarkly/go-server-sdk/v7/testhelpers/ldtestdata"
	middleware "github.com/oapi-codegen/gin-middleware"
	"github.com/stretchr/testify/require"

	"github.com/e2b-dev/infra/packages/api/internal/api"
	templatecache "github.com/e2b-dev/infra/packages/api/internal/cache/templates"
	"github.com/e2b-dev/infra/packages/api/internal/utils"
	"github.com/e2b-dev/infra/packages/auth/pkg/auth"
	authtypes "github.com/e2b-dev/infra/packages/auth/pkg/types"
	authqueries "github.com/e2b-dev/infra/packages/db/pkg/auth/queries"
	"github.com/e2b-dev/infra/packages/db/pkg/testutils"
	"github.com/e2b-dev/infra/packages/shared/pkg/featureflags"
	redisutils "github.com/e2b-dev/infra/packages/shared/pkg/redis"
)

func TestPostSandboxesTransformMissingTeam(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		setTeam bool
		team    *authtypes.Team
	}{
		{name: "absent context"},
		{name: "nil team", setTeam: true},
		{name: "nil team record", setTeam: true, team: &authtypes.Team{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			store := &APIStore{}
			router := gin.New()
			router.POST("/sandboxes/transform", func(c *gin.Context) {
				if tc.setTeam {
					auth.SetTeamInfoForTest(t, c, tc.team)
				}
				store.PostSandboxesTransform(c)
			})
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/sandboxes/transform", strings.NewReader(`{"templateName":"ubuntu"}`))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set(auth.HeaderAdminToken, "admin-token")
			recorder := httptest.NewRecorder()

			// No recovery middleware: a panic fails the test directly.
			router.ServeHTTP(recorder, req)
			require.Equal(t, http.StatusBadRequest, recorder.Code)
			var response api.Error
			require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
			require.EqualValues(t, http.StatusBadRequest, response.Code)
			require.Contains(t, response.Message, "X-Team-ID")
		})
	}
}

type transformAuthService struct {
	auth.Service

	team *authtypes.Team
}

func (s transformAuthService) GetTeamByID(_ context.Context, teamID uuid.UUID) (*authtypes.Team, error) {
	if teamID != s.team.ID {
		return nil, nil
	}

	return s.team, nil
}

func newTransformAuthRouter(t *testing.T, store *APIStore, team *authtypes.Team) *gin.Engine {
	t.Helper()

	spec, err := api.GetSpec()
	require.NoError(t, err)
	spec.Servers = nil
	router := gin.New()
	router.Use(middleware.OapiRequestValidatorWithOptions(spec, &middleware.Options{
		ErrorHandler: func(c *gin.Context, message string, fallbackStatusCode int) {
			utils.ErrorHandler(c, message, max(c.Writer.Status(), fallbackStatusCode))
		},
		MultiErrorHandler: utils.MultiErrorHandler,
		Options: openapi3filter.Options{
			AuthenticationFunc: auth.CreateAuthenticationFunc([]auth.Authenticator{
				auth.NewApiKeyAuthenticator(func(_ context.Context, _ *gin.Context, key string) (*authtypes.Team, *auth.APIError) {
					if key != "e2b_transform-test" {
						return nil, &auth.APIError{Code: http.StatusUnauthorized, ClientMsg: "Invalid API key", Err: errors.New("invalid API key")}
					}

					return team, nil
				}),
				auth.NewAuthProviderBearerAuthenticator(func(context.Context, *gin.Context, string) (uuid.UUID, *auth.APIError) {
					return uuid.Nil, &auth.APIError{Code: http.StatusUnauthorized, ClientMsg: "Invalid auth provider token", Err: errors.New("invalid token")}
				}),
				auth.NewAuthProviderTeamAuthenticator(func(context.Context, *gin.Context, string) (*authtypes.Team, *auth.APIError) {
					return nil, &auth.APIError{Code: http.StatusUnauthorized, ClientMsg: "Invalid auth provider team", Err: errors.New("invalid team")}
				}),
				auth.NewAdminApiKeyAuthenticator("admin-token"),
				auth.NewAdminJWTAuthenticator(nil),
				auth.NewAdminTeamAuthenticator(store.GetTeamFromAdminToken),
			}, nil),
			MultiError: true,
		},
		SilenceServersWarning: true,
	}))
	api.RegisterHandlers(router, store)

	return router
}

func TestPostSandboxesTransformAuthentication(t *testing.T) {
	t.Parallel()

	team := &authtypes.Team{Team: &authqueries.Team{ID: uuid.New(), Slug: "test-team"}}
	for _, tc := range []struct {
		name       string
		adminToken string
		teamID     string
		apiKey     string
		want       int
		message    string
	}{
		{name: "no credentials", want: http.StatusUnauthorized},
		{name: "team header alone", teamID: team.ID.String(), want: http.StatusUnauthorized},
		{name: "admin without team", adminToken: "admin-token", want: http.StatusUnauthorized},
		{name: "invalid admin", adminToken: "wrong-token", teamID: team.ID.String(), want: http.StatusUnauthorized},
		{name: "malformed team", adminToken: "admin-token", teamID: "not-a-uuid", want: http.StatusBadRequest, message: "Invalid team ID"},
		{name: "unknown team", adminToken: "admin-token", teamID: uuid.NewString(), want: http.StatusNotFound, message: "Team not found"},
		{name: "admin with team reaches handler", adminToken: "admin-token", teamID: team.ID.String(), want: http.StatusBadRequest, message: "Invalid template reference"},
		{name: "API key without team header reaches handler", apiKey: "e2b_transform-test", want: http.StatusBadRequest, message: "Invalid template reference"},
		{name: "invalid API key", apiKey: "e2b_wrong", want: http.StatusUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			store := &APIStore{authService: transformAuthService{team: team}}
			router := newTransformAuthRouter(t, store, team)
			// Invalid template syntax stops after authentication, before any DB lookup.
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/sandboxes/transform", strings.NewReader(`{"templateName":"bad:name:extra"}`))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set(auth.HeaderAdminToken, tc.adminToken)
			req.Header.Set(auth.HeaderTeamID, tc.teamID)
			req.Header.Set(auth.HeaderAPIKey, tc.apiKey)
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, req)

			require.Equal(t, tc.want, recorder.Code, recorder.Body.String())
			if tc.message != "" {
				require.Contains(t, recorder.Body.String(), tc.message)
			}
		})
	}
}

func TestPostSandboxesTransformAuthenticatedSuccess(t *testing.T) {
	t.Parallel()

	db := testutils.SetupDatabase(t)
	redis := redisutils.SetupInstance(t)
	flags, err := featureflags.NewClientWithDatasource(ldtestdata.DataSource())
	require.NoError(t, err)
	authService, err := auth.NewAuthService(t.Context(), redis, db.AuthDB, auth.ProviderConfig{}, http.DefaultClient)
	require.NoError(t, err)
	store := &APIStore{
		templateCache: templatecache.NewTemplateCache(db.SqlcClient, redis),
		featureFlags:  flags,
		authService:   authService,
	}
	t.Cleanup(func() {
		ctx := context.WithoutCancel(t.Context())
		require.NoError(t, store.templateCache.Close(ctx))
		require.NoError(t, flags.Close(ctx))
		require.NoError(t, authService.Close(ctx))
	})

	teamID := testutils.CreateTestTeam(t, db)
	team, err := authService.GetTeamByID(t.Context(), teamID)
	require.NoError(t, err)
	templateID := testutils.CreateTestTemplate(t, db, teamID)
	alias := testutils.CreateTestTemplateAliasWithNamespace(t, db, templateID, &team.Slug)
	buildID := testutils.CreateTestBuild(t, t.Context(), db, templateID, "ready")
	require.NoError(t, db.SqlcClient.TestsRawSQL(t.Context(),
		"UPDATE public.env_builds SET envd_version = 'v0.3.0' WHERE id = $1", buildID))
	testutils.CreateTestBuildAssignment(t, t.Context(), db, templateID, buildID, "default")
	router := newTransformAuthRouter(t, store, team)

	for _, tc := range []struct {
		name    string
		headers map[string]string
	}{
		{name: "admin token with team", headers: map[string]string{auth.HeaderAdminToken: "admin-token", auth.HeaderTeamID: teamID.String()}},
		{name: "API key without team header", headers: map[string]string{auth.HeaderAPIKey: "e2b_transform-test"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			body, err := json.Marshal(api.NewSandboxTransform{TemplateName: alias})
			require.NoError(t, err)
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/sandboxes/transform", strings.NewReader(string(body)))
			req.Header.Set("Content-Type", "application/json")
			for key, value := range tc.headers {
				req.Header.Set(key, value)
			}
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, req)

			response, err := api.ParsePostSandboxesTransformResponse(recorder.Result())
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, response.StatusCode(), recorder.Body.String())
			require.NotNil(t, response.JSON200)
			sandbox := response.JSON200.Sandbox
			require.Equal(t, teamID.String(), *sandbox.TeamId)
			require.Equal(t, templateID, *sandbox.TemplateId)
			require.Equal(t, buildID.String(), *sandbox.BuildId)
			require.Equal(t, team.Limits.MaxLengthHours, *sandbox.MaxSandboxLength)
			require.NotEmpty(t, *sandbox.SandboxId)
		})
	}
}
