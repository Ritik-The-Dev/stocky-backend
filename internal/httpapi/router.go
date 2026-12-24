package httpapi

import (
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/sirupsen/logrus"

	"github.com/Ritik-The-Dev/stocky-backend/internal/service"
)

// NewRouter wires all HTTP routes and middleware.
func NewRouter(svc *service.Service, log *logrus.Logger, apiKey string) *gin.Engine {
	r := gin.New()
	r.Use(RequestID(), RequestLogger(log), Recovery(log), Timeout(30*time.Second))

	h := NewHandler(svc, log)

	r.GET("/healthz", h.Health)

	// Reads
	r.GET("/today-stocks/:userId", h.TodayStocks)
	r.GET("/historical-inr/:userId", h.HistoricalINR)
	r.GET("/stats/:userId", h.Stats)
	r.GET("/portfolio/:userId", h.Portfolio)

	// Writes (optionally protected by X-API-Key)
	writes := r.Group("")
	writes.Use(APIKey(apiKey))
	writes.POST("/users", h.CreateUser)
	writes.POST("/reward", h.CreateReward)
	writes.POST("/rewards/:rewardId/adjustments", h.CreateAdjustment)
	writes.POST("/admin/corporate-actions", h.CreateCorporateAction)

	// JSON 404 / 405 envelopes instead of Gin's plain-text defaults.
	r.HandleMethodNotAllowed = true
	r.NoRoute(func(c *gin.Context) {
		c.JSON(http.StatusNotFound, gin.H{"error": gin.H{"code": "NOT_FOUND", "message": "route not found"}})
	})
	r.NoMethod(func(c *gin.Context) {
		c.JSON(http.StatusMethodNotAllowed, gin.H{"error": gin.H{"code": "METHOD_NOT_ALLOWED", "message": "method not allowed for this route"}})
	})

	return r
}
