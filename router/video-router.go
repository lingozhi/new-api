package router

import (
	"github.com/QuantumNous/new-api/controller"
	"github.com/QuantumNous/new-api/middleware"

	"github.com/gin-gonic/gin"
)

func SetVideoRouter(router *gin.Engine) {
	miniMaxV2CreateRouter := router.Group("/v2")
	miniMaxV2CreateRouter.Use(middleware.RouteTag("relay"))
	miniMaxV2CreateRouter.Use(
		middleware.SystemPerformanceCheck(),
		middleware.TokenAuth(),
		middleware.ModelRequestRateLimit(),
		middleware.Distribute(),
	)
	{
		miniMaxV2CreateRouter.POST("/video_generation", controller.RelayTask)
	}

	miniMaxV2QueryRouter := router.Group("/v2")
	miniMaxV2QueryRouter.Use(middleware.RouteTag("relay"))
	miniMaxV2QueryRouter.Use(
		middleware.SystemPerformanceCheck(),
		middleware.TokenAuthReadOnly(),
		middleware.ModelRequestRateLimit(),
	)
	{
		miniMaxV2QueryRouter.GET("/query/video_generation/:task_id", controller.RelayTaskFetch)
	}

	videoSharedRouter := router.Group("/v1")
	videoSharedRouter.Use(middleware.RouteTag("relay"))
	videoSharedRouter.Use(middleware.TokenAuth())
	videoSharedRouter.Use(middleware.SystemPerformanceCheck())
	videoSharedRouter.POST(
		"/video/generations",
		middleware.PinTaskPluginEndpoint(),
		middleware.TaskPluginEndpointOnly(middleware.ModelRequestRateLimit()),
		middleware.PrepareTaskPluginEndpoint(),
		middleware.Distribute(),
		func(c *gin.Context) {
			controller.RelayTaskPluginEndpoint(c, controller.RelayTask)
		},
	)

	videoV1Router := router.Group("/v1")
	videoV1Router.Use(middleware.RouteTag("relay"))
	videoV1Router.Use(middleware.TokenAuth(), middleware.Distribute())
	{
		videoV1Router.POST("/videos/generations", controller.RelayTask)
		videoV1Router.POST("/media/uploads", controller.ArgolinkMediaUpload)
		videoV1Router.GET("/video/generations/:task_id", controller.RelayTaskFetch)
		videoV1Router.POST("/videos/:video_id/remix", controller.RelayTask)
	}

	depthMediaV1Router := router.Group("/v1")
	depthMediaV1Router.Use(middleware.RouteTag("relay"))
	depthMediaV1Router.Use(middleware.DepthMediaRequestConvert(), middleware.TokenAuth(), middleware.Distribute())
	{
		depthMediaV1Router.POST("/depth/jobs", controller.RelayTask)
		depthMediaV1Router.GET("/depth/jobs/:task_id", controller.RelayTaskFetch)
		depthMediaV1Router.POST("/media/jobs", controller.RelayTask)
		depthMediaV1Router.GET("/media/jobs/:task_id", controller.RelayTaskFetch)
	}
}
