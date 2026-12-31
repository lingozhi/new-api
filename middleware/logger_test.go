package middleware

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSanitizeAccessLogPathRedactsSensitiveQuery(t *testing.T) {
	testCases := []struct {
		name        string
		path        string
		notContains []string
		contains    []string
	}{
		{
			name:     "path without query remains unchanged",
			path:     "/api/status",
			contains: []string{"/api/status"},
		},
		{
			name:        "private key is redacted while ordinary query remains",
			path:        "/api/option/waffo-pancake/catalog?merchant_id=MER_123&private_key=secret-material",
			notContains: []string{"secret-material"},
			contains:    []string{"merchant_id=MER_123", "private_key=%5BREDACTED%5D"},
		},
		{
			name:        "token and secret names are matched case insensitively",
			path:        "/api/example?Access_Token=token-value&clientSecret=secret-value",
			notContains: []string{"token-value", "secret-value"},
			contains:    []string{"Access_Token=%5BREDACTED%5D", "clientSecret=%5BREDACTED%5D"},
		},
		{
			name:        "hyphenated credentials and authorization are redacted",
			path:        "/api/example?api-key=api-secret&private-key=private-secret&authorization=bearer-secret",
			notContains: []string{"api-secret", "private-secret", "bearer-secret"},
			contains:    []string{"api-key=%5BREDACTED%5D", "private-key=%5BREDACTED%5D", "authorization=%5BREDACTED%5D"},
		},
		{
			name:        "oauth code and turnstile response are redacted",
			path:        "/api/oauth/github?code=oauth-secret&state=public-state&turnstile=turnstile-secret",
			notContains: []string{"oauth-secret", "turnstile-secret"},
			contains:    []string{"code=%5BREDACTED%5D", "state=public-state", "turnstile=%5BREDACTED%5D"},
		},
		{
			name:        "malformed query is removed rather than logged raw",
			path:        "/api/example?private_key=secret%ZZ",
			notContains: []string{"secret%ZZ"},
			contains:    []string{"/api/example?%5BREDACTED%5D"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			requestPath, rawQuery, _ := strings.Cut(tc.path, "?")
			actual := sanitizeAccessLogPath(requestPath, rawQuery)
			for _, value := range tc.notContains {
				assert.False(t, strings.Contains(actual, value), "sanitized path must not contain %q", value)
			}
			for _, value := range tc.contains {
				assert.True(t, strings.Contains(actual, value), "sanitized path must contain %q: %s", value, actual)
			}
		})
	}
}

func TestAccessLogRedactsSensitiveQueryAfterEncodedPathQuestionMark(t *testing.T) {
	gin.SetMode(gin.TestMode)
	var logs bytes.Buffer
	common.LogWriterMu.Lock()
	previousWriter := gin.DefaultWriter
	gin.DefaultWriter = &logs
	common.LogWriterMu.Unlock()
	t.Cleanup(func() {
		common.LogWriterMu.Lock()
		gin.DefaultWriter = previousWriter
		common.LogWriterMu.Unlock()
	})

	engine := gin.New()
	SetUpLogger(engine)
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/v1/models%3Fignored?key=relay-secret&private_key=pancake-secret", nil)
	engine.ServeHTTP(recorder, request)

	require.Equal(t, http.StatusNotFound, recorder.Code)
	assert.Contains(t, logs.String(), "/v1/models%3Fignored?key=%2A%2A%2Amasked%2A%2A%2A&private_key=%2A%2A%2Amasked%2A%2A%2A")
	assert.NotContains(t, logs.String(), "relay-secret")
	assert.NotContains(t, logs.String(), "pancake-secret")
}

func TestHasServerCredentialQuery(t *testing.T) {
	testCases := []struct {
		name     string
		query    string
		expected bool
	}{
		{name: "private key", query: "private-key=pancake-secret", expected: true},
		{name: "api key", query: "api_key=provider-secret", expected: true},
		{name: "authorization", query: "authorization=Bearer+secret", expected: true},
		{name: "oauth callback remains redirectable", query: "code=oauth-code&state=state", expected: false},
		{name: "frontend token filter remains redirectable", query: "token=filter-value", expected: false},
		{name: "malformed query fails closed", query: "tab=%ZZ", expected: true},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.expected, HasServerCredentialQuery(tc.query))
		})
	}
}

func TestSetUpLoggerMasksQueryCredentials(t *testing.T) {
	previousMode, previousWriter := gin.Mode(), gin.DefaultWriter
	gin.SetMode(gin.TestMode)
	t.Cleanup(func() {
		gin.SetMode(previousMode)
		gin.DefaultWriter = previousWriter
	})

	for _, tc := range []struct{ target, loggedPath string }{
		{"/v1/models?%6bey=first&key=second&API-Key=third&session_token=fourth&alt=sse",
			"/v1/models?API-Key=%2A%2A%2Amasked%2A%2A%2A&alt=sse&key=%2A%2A%2Amasked%2A%2A%2A&session_token=%2A%2A%2Amasked%2A%2A%2A"},
		{"/v1/models%23test%25?key=#secret&alt=#sse",
			"/v1/models%23test%25?alt=%23sse&key=%2A%2A%2Amasked%2A%2A%2A"},
		{"//v1%2Fmodels?key=secret", "//v1%2Fmodels?key=%2A%2A%2Amasked%2A%2A%2A"},
		{"/v1/models?key=bad%ZZ&%ZZ=bad&token=bad;other=true&alt=sse", "/v1/models?alt=sse"},
		{"/v1/models?key=bad%ZZ", "/v1/models?"},
		{"/v1/models?alt=sse&api-version=2024-02-01", "/v1/models?alt=sse&api-version=2024-02-01"},
		{"/api/verification?turnstile=private-code", "/api/verification?turnstile=%2A%2A%2Amasked%2A%2A%2A"},
		{"/v1/models", "/v1/models"},
		{"/%61pi/oauth/test?code=secret&state=secret", "/api/oauth/test"},
	} {
		t.Run(tc.target, func(t *testing.T) {
			var output bytes.Buffer
			gin.DefaultWriter = &output
			router := gin.New()
			SetUpLogger(router)
			request := httptest.NewRequest(http.MethodGet, tc.target, nil)
			originalURL := *request.URL
			router.NoRoute(func(c *gin.Context) {
				assert.Equal(t, originalURL, *c.Request.URL)
				assert.Equal(t, tc.target, c.Request.RequestURI)
				c.Status(http.StatusUnauthorized)
			})
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)

			require.Equal(t, http.StatusUnauthorized, response.Code)
			_, loggedPath, found := strings.Cut(strings.TrimSuffix(output.String(), "\n"), "GET ")
			require.True(t, found)
			assert.Equal(t, tc.loggedPath, loggedPath)
			assert.Equal(t, originalURL, *request.URL)
			assert.Equal(t, tc.target, request.RequestURI)
		})
	}
}

func TestAccessAndPanicLogsFollowLogRotation(t *testing.T) {
	previousMode, previousWriter, previousErrorWriter := gin.Mode(), gin.DefaultWriter, gin.DefaultErrorWriter
	previousLogDir := *common.LogDir
	gin.SetMode(gin.TestMode)
	*common.LogDir = t.TempDir()
	t.Cleanup(func() {
		gin.SetMode(previousMode)
		gin.DefaultWriter, gin.DefaultErrorWriter = previousWriter, previousErrorWriter
		*common.LogDir = previousLogDir
	})

	logger.SetupLogger()
	router := gin.New()
	router.Use(PanicRecover())
	SetUpLogger(router)
	router.GET("/ok/:step", func(c *gin.Context) { c.Status(http.StatusNoContent) })
	router.GET("/panic", func(c *gin.Context) { panic("rotation-panic-marker") })

	router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/ok/before-rotation", nil))
	content, err := os.ReadFile(logger.GetCurrentLogPath())
	require.NoError(t, err)
	assert.Contains(t, string(content), "/ok/before-rotation")

	// Rotation closes the file the middleware saw at startup. The new file may
	// reuse the old name when both calls land in the same second; the checks
	// below hold either way because only the new descriptor stays open.
	logger.SetupLogger()
	router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/ok/after-rotation", nil))
	panicResponse := httptest.NewRecorder()
	router.ServeHTTP(panicResponse, httptest.NewRequest(http.MethodGet, "/panic", nil))
	require.Equal(t, http.StatusInternalServerError, panicResponse.Code)

	content, err = os.ReadFile(logger.GetCurrentLogPath())
	require.NoError(t, err)
	assert.Contains(t, string(content), "/ok/after-rotation")
	assert.Contains(t, string(content), "[Recovery]")
	assert.Contains(t, string(content), "rotation-panic-marker\n")
	assert.Contains(t, string(content), "middleware/logger_test.go")
}

func TestSetUpLoggerOmitsQueryCredentialsTakenOutByHandlers(t *testing.T) {
	previousMode, previousWriter := gin.Mode(), gin.DefaultWriter
	gin.SetMode(gin.TestMode)
	t.Cleanup(func() {
		gin.SetMode(previousMode)
		gin.DefaultWriter = previousWriter
	})

	for _, tc := range []struct{ target, loggedPath string }{
		{"/v1beta/models/veo:predictLongRunning?key=sk-secret", "/v1beta/models/veo:predictLongRunning"},
		{"/v1beta/models/veo:predictLongRunning?key=sk-secret&alt=sse", "/v1beta/models/veo:predictLongRunning?alt=sse"},
	} {
		t.Run(tc.target, func(t *testing.T) {
			var output bytes.Buffer
			gin.DefaultWriter = &output
			router := gin.New()
			SetUpLogger(router)
			router.POST("/v1beta/models/:action", NativeRouteCredential("google"), func(c *gin.Context) {
				c.Status(http.StatusNoContent)
			})
			response := httptest.NewRecorder()
			router.ServeHTTP(response, httptest.NewRequest(http.MethodPost, tc.target, nil))

			require.Equal(t, http.StatusNoContent, response.Code)
			assert.NotContains(t, output.String(), "sk-secret")
			_, loggedPath, found := strings.Cut(strings.TrimSuffix(output.String(), "\n"), "POST ")
			require.True(t, found)
			assert.Equal(t, tc.loggedPath, loggedPath)
		})
	}
}
