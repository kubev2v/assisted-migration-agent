package v2

import (
	"fmt"
	"net/http"

	"github.com/gin-gonic/gin"

	v2 "github.com/kubev2v/assisted-migration-agent/agent/api/v2"
	vmfilter "github.com/kubev2v/assisted-migration-agent/internal/filter"
	srvErrors "github.com/kubev2v/assisted-migration-agent/pkg/errors"
)

// CalculateMigrationComplexity calculates migration complexity for the latest collection.
// (POST /complexity-estimation)
func (h *Handler) CalculateMigrationComplexity(c *gin.Context) {
	var req v2.MigrationComplexityRequest
	err := c.ShouldBindJSON(&req)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": validationErrorMessage(err)})
		return
	}

	var expression string
	if req.FilterExpression != nil {
		expression = *req.FilterExpression
		_, err = vmfilter.ParseWithDefaultMap([]byte(expression))
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("expression filter is invalid: %v", err)})
			return
		}
	}

	estimationSvc, err := h.svc.LatestEstimationService()
	if err != nil {
		if srvErrors.IsResourceNotFoundError(err) {
			c.JSON(http.StatusNotFound, gin.H{"error": "no collections found"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	result, err := estimationSvc.CalculateMigrationComplexity(c.Request.Context(), expression)
	if err != nil {
		if srvErrors.IsResourceNotFoundError(err) {
			c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
			return
		}
		if srvErrors.IsValidationError(err) {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	c.JSON(http.StatusOK, v2.NewMigrationComplexityResponseFromModel(*result))
}

// CalculateMigrationEstimation calculates migration time estimation for the latest collection.
// (POST /migration-estimation)
func (h *Handler) CalculateMigrationEstimation(c *gin.Context) {
	var req v2.MigrationEstimationRequest
	err := c.ShouldBindJSON(&req)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": validationErrorMessage(err)})
		return
	}

	params := req.ToModel()
	if req.FilterExpression != nil {
		_, err = vmfilter.ParseWithDefaultMap([]byte(params.Expression))
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("expression filter is invalid: %v", err)})
			return
		}
	}

	estimationSvc, err := h.svc.LatestEstimationService()
	if err != nil {
		if srvErrors.IsResourceNotFoundError(err) {
			c.JSON(http.StatusNotFound, gin.H{"error": "no collections found"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	result, err := estimationSvc.CalculateMigrationEstimation(c.Request.Context(), params)
	if err != nil {
		if srvErrors.IsValidationError(err) {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		if srvErrors.IsResourceNotFoundError(err) {
			c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	c.JSON(http.StatusOK, v2.NewMigrationEstimationResponseFromModel(*result))
}

// CalculateMigrationEstimationByComplexity calculates migration time estimation
// broken down by combined OS+Disk complexity.
// (POST /migration-estimation/by-complexity)
func (h *Handler) CalculateMigrationEstimationByComplexity(c *gin.Context) {
	var req v2.MigrationEstimationRequest
	err := c.ShouldBindJSON(&req)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": validationErrorMessage(err)})
		return
	}

	params := req.ToModel()
	if req.FilterExpression != nil {
		_, err = vmfilter.ParseWithDefaultMap([]byte(params.Expression))
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("expression filter is invalid: %v", err)})
			return
		}
	}

	estimationSvc, err := h.svc.LatestEstimationService()
	if err != nil {
		if srvErrors.IsResourceNotFoundError(err) {
			c.JSON(http.StatusNotFound, gin.H{"error": "no collections found"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	result, err := estimationSvc.CalculateMigrationEstimationByComplexity(c.Request.Context(), params)
	if err != nil {
		if srvErrors.IsValidationError(err) {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		if srvErrors.IsResourceNotFoundError(err) {
			c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	c.JSON(http.StatusOK, v2.NewMigrationEstimationByComplexityResponseFromModel(*result))
}
