package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/shopspring/decimal"
	"github.com/sirupsen/logrus"

	"github.com/Ritik-The-Dev/stocky-backend/internal/apierr"
	"github.com/Ritik-The-Dev/stocky-backend/internal/service"
)

// Handler holds dependencies for HTTP handlers.
type Handler struct {
	svc *service.Service
	log *logrus.Logger
}

// NewHandler constructs a Handler.
func NewHandler(svc *service.Service, log *logrus.Logger) *Handler {
	return &Handler{svc: svc, log: log}
}

func (h *Handler) CreateUser(c *gin.Context) {
	var req struct {
		Name  string `json:"name"`
		Email string `json:"email"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		writeError(c, h.log, badJSON(err))
		return
	}
	out, err := h.svc.CreateUser(c.Request.Context(), service.CreateUserInput{Name: req.Name, Email: req.Email})
	if err != nil {
		writeError(c, h.log, err)
		return
	}
	c.JSON(http.StatusCreated, out)
}

func (h *Handler) CreateReward(c *gin.Context) {
	var req struct {
		UserID         string          `json:"userId"`
		StockSymbol    string          `json:"stockSymbol"`
		Quantity       decimal.Decimal `json:"quantity"`
		RewardedAt     *string         `json:"rewardedAt"`
		IdempotencyKey string          `json:"idempotencyKey"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		writeError(c, h.log, badJSON(err))
		return
	}

	key := c.GetHeader("Idempotency-Key")
	if strings.TrimSpace(key) == "" {
		key = req.IdempotencyKey
	}

	var rewardedAtPtr *time.Time
	if req.RewardedAt != nil && strings.TrimSpace(*req.RewardedAt) != "" {
		parsed, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(*req.RewardedAt))
		if err != nil {
			writeError(c, h.log, apierr.BadRequest("INVALID_REWARDED_AT", "rewardedAt must be an RFC3339 timestamp (e.g. 2026-12-24T09:30:00+05:30)"))
			return
		}
		rewardedAtPtr = &parsed
	}

	out, err := h.svc.CreateReward(c.Request.Context(), service.CreateRewardInput{
		UserID:         req.UserID,
		StockSymbol:    req.StockSymbol,
		Quantity:       req.Quantity,
		RewardedAt:     rewardedAtPtr,
		IdempotencyKey: key,
	})
	if err != nil {
		writeError(c, h.log, err)
		return
	}
	status := http.StatusCreated
	if out.Reward.Replayed {
		status = http.StatusOK
	}
	c.JSON(status, out)
}

func (h *Handler) CreateAdjustment(c *gin.Context) {
	var req struct {
		Quantity       decimal.Decimal `json:"quantity"`
		Reason         string          `json:"reason"`
		IdempotencyKey string          `json:"idempotencyKey"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		writeError(c, h.log, badJSON(err))
		return
	}
	key := c.GetHeader("Idempotency-Key")
	if strings.TrimSpace(key) == "" {
		key = req.IdempotencyKey
	}
	out, err := h.svc.CreateAdjustment(c.Request.Context(), service.CreateAdjustmentInput{
		RewardID:       c.Param("rewardId"),
		Quantity:       req.Quantity,
		Reason:         req.Reason,
		IdempotencyKey: key,
	})
	if err != nil {
		writeError(c, h.log, err)
		return
	}
	status := http.StatusCreated
	if out.Adjustment.Replayed {
		status = http.StatusOK
	}
	c.JSON(status, out)
}

func (h *Handler) CreateCorporateAction(c *gin.Context) {
	var req struct {
		StockSymbol     string           `json:"stockSymbol"`
		ActionType      string           `json:"actionType"`
		Ratio           *decimal.Decimal `json:"ratio"`
		SuccessorSymbol string           `json:"successorSymbol"`
		CashPerShareInr *decimal.Decimal `json:"cashPerShareInr"`
		EffectiveDate   string           `json:"effectiveDate"`
		Notes           string           `json:"notes"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		writeError(c, h.log, badJSON(err))
		return
	}
	out, err := h.svc.CreateCorporateAction(c.Request.Context(), service.CreateCorporateActionInput{
		StockSymbol:     req.StockSymbol,
		ActionType:      req.ActionType,
		Ratio:           req.Ratio,
		SuccessorSymbol: req.SuccessorSymbol,
		CashPerShareInr: req.CashPerShareInr,
		EffectiveDate:   req.EffectiveDate,
		Notes:           req.Notes,
	})
	if err != nil {
		writeError(c, h.log, err)
		return
	}
	c.JSON(http.StatusCreated, out)
}

func (h *Handler) TodayStocks(c *gin.Context) {
	out, err := h.svc.TodayStocks(c.Request.Context(), c.Param("userId"))
	if err != nil {
		writeError(c, h.log, err)
		return
	}
	c.JSON(http.StatusOK, out)
}

func (h *Handler) HistoricalINR(c *gin.Context) {
	out, err := h.svc.HistoricalINR(c.Request.Context(), c.Param("userId"), c.Query("from"), c.Query("to"))
	if err != nil {
		writeError(c, h.log, err)
		return
	}
	c.JSON(http.StatusOK, out)
}

func (h *Handler) Stats(c *gin.Context) {
	out, err := h.svc.Stats(c.Request.Context(), c.Param("userId"))
	if err != nil {
		writeError(c, h.log, err)
		return
	}
	c.JSON(http.StatusOK, out)
}

func (h *Handler) Portfolio(c *gin.Context) {
	out, err := h.svc.Portfolio(c.Request.Context(), c.Param("userId"))
	if err != nil {
		writeError(c, h.log, err)
		return
	}
	c.JSON(http.StatusOK, out)
}

func (h *Handler) Health(c *gin.Context) {
	if err := h.svc.Ping(c.Request.Context()); err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"status": "unhealthy", "error": "database unreachable"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "ok", "service": "stocky-backend", "time": time.Now().UTC()})
}

func badJSON(err error) error {
	return apierr.BadRequest("INVALID_REQUEST", "request body is invalid: "+err.Error())
}

func writeError(c *gin.Context, log *logrus.Logger, err error) {
	var appErr *apierr.Error
	if errors.As(err, &appErr) {
		c.JSON(appErr.Status, gin.H{"error": gin.H{"code": appErr.Code, "message": appErr.Message}})
		return
	}
	if errors.Is(err, context.DeadlineExceeded) {
		c.JSON(http.StatusGatewayTimeout, gin.H{"error": gin.H{"code": "REQUEST_TIMEOUT", "message": "request timed out"}})
		return
	}
	if errors.Is(err, context.Canceled) {
		c.JSON(499, gin.H{"error": gin.H{"code": "REQUEST_CANCELED", "message": "client canceled the request"}})
		return
	}
	log.WithError(err).WithField("requestId", c.GetString("request_id")).Error("unhandled error")
	c.JSON(http.StatusInternalServerError, gin.H{"error": gin.H{"code": "INTERNAL_ERROR", "message": "internal server error"}})
}
