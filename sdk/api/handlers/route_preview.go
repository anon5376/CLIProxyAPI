package handlers

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/constant"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// PreviewChatRoute explains a fresh /v1/chat/completions request through the operator API.
func (h *BaseAPIHandler) PreviewChatRoute(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	model := strings.TrimSpace(c.Query("model"))
	if model == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "supply a model alias from GET /v1/models"})
		return
	}
	if h.AuthManager == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "routing manager unavailable"})
		return
	}
	result := struct {
		RequestedModel string                `json:"requested_model"`
		RouteModel     string                `json:"route_model,omitempty"`
		Routes         []auth.RouteCandidate `json:"routes,omitempty"`
		Deferred       string                `json:"deferred,omitempty"`
	}{RequestedModel: model}
	if modelRoutersEnabled(h.modelRouterHost(), "") {
		result.Deferred = "A model-router plugin selects the route when the request arrives."
		c.JSON(http.StatusOK, result)
		return
	}
	providers, resolved, errMsg := h.providersForExecution(model, model, false, modelRouteDecision{}, modelExecutionOptions{})
	if errMsg != nil {
		h.WriteErrorResponse(c, errMsg)
		return
	}
	result.RouteModel = resolved
	if requestInterceptorsEnabled(h.interceptorHost()) {
		result.Deferred = "A request interceptor can change the route when the request arrives."
		c.JSON(http.StatusOK, result)
		return
	}
	var err error
	result.Routes, result.Deferred, err = h.AuthManager.PreviewRoutes(c.Request.Context(), adjustExecutionProvidersForEntryProtocol(constant.OpenAI, providers), resolved)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, result)
}
