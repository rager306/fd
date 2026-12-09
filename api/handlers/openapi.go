package handlers

import (
	"net/http"

	"fd-api/openapi"

	"github.com/gin-gonic/gin"
)

// NewOpenAPIHandler returns the embedded OpenAPI 3.1 JSON document.
func NewOpenAPIHandler() gin.HandlerFunc {
	raw := openapi.RawJSON()
	return func(c *gin.Context) {
		c.Data(http.StatusOK, "application/json; charset=utf-8", raw)
	}
}
