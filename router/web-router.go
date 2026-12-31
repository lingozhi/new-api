package router

import (
	"embed"
	"net/http"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/controller"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/gin-contrib/gzip"
	"github.com/gin-gonic/gin"
)

// WebAssets holds the embedded dashboard frontend assets.
type WebAssets struct {
	BuildFS   embed.FS
	IndexPage []byte
}

const waffoDomainVerificationToken = "14f79916f4b7d9a0430c3e1b58dfd289"

func serveWaffoDomainVerification(c *gin.Context) {
	c.Data(http.StatusOK, "text/plain; charset=utf-8", []byte(waffoDomainVerificationToken))
}

func registerWaffoDomainVerificationRoutes(router *gin.Engine) {
	router.GET("/.well-known/waffo-challenge.txt", serveWaffoDomainVerification)
	router.GET("/.well-known/waffo-verify.txt", serveWaffoDomainVerification)
}

func SetWebRouter(router *gin.Engine, assets WebAssets, pluginDispatcher gin.HandlerFunc) {
	registerWaffoDomainVerificationRoutes(router)

	frontendFS := common.EmbedFolder(assets.BuildFS, "web/dist")
	compress := gzip.Gzip(gzip.DefaultCompression)

	router.NoRoute(
		pluginDispatcher,
		middleware.RouteTag("web"),
		func(c *gin.Context) {
			// ServeFrontendFiles sends build files already compressed.
			if !frontendFS.Exists("/", c.Request.URL.Path) {
				compress(c)
			}
		},
		middleware.AccessTokenAudit(),
		middleware.GlobalWebRateLimit(frontendFS),
		middleware.Cache(),
		middleware.ServeFrontendFiles(frontendFS),
		webNoRouteHandler(assets),
	)
}

func webNoRouteHandler(assets WebAssets) gin.HandlerFunc {
	return func(c *gin.Context) {
		if isBackendPath(c.Request.URL.Path) || middleware.HasServerCredentialQuery(c.Request.URL.RawQuery) {
			controller.RelayNotFound(c)
			return
		}
		c.Header("Cache-Control", "no-store")
		c.Data(http.StatusOK, "text/html; charset=utf-8", assets.IndexPage)
	}
}
