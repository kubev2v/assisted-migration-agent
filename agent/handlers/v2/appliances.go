package v2

import (
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.uber.org/zap"

	v2 "github.com/kubev2v/assisted-migration-agent/agent/api/v2"
	vmfilter "github.com/kubev2v/assisted-migration-agent/internal/filter"
	srvErrors "github.com/kubev2v/assisted-migration-agent/pkg/errors"
)

// ListAppliances returns detected appliances for a collection.
// (GET /collections/{id}/appliances)
func (h *Handler) ListAppliances(c *gin.Context, id string) {
	applianceSvc, err := h.svc.ApplianceService(id)
	if err != nil {
		if srvErrors.IsResourceNotFoundError(err) {
			c.JSON(http.StatusNotFound, gin.H{"error": "collection not found"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	noFilter := ""
	appliances, err := applianceSvc.List(c.Request.Context(), noFilter)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("failed to list appliances: %v", err)})
		return
	}

	c.JSON(http.StatusOK, v2.NewApplianceList(appliances))
}

// ListGroupAppliances returns detected appliances for a group.
// (GET /groups/{groupId}/appliances)
func (h *Handler) ListGroupAppliances(c *gin.Context, groupId string) {
	gid, err := uuid.Parse(groupId)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid group ID"})
		return
	}

	groupSvc, err := h.svc.LatestGroupService()
	if err != nil {
		if srvErrors.IsResourceNotFoundError(err) {
			c.JSON(http.StatusNotFound, gin.H{"error": "no collections found"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	appliances, err := groupSvc.ListAppliances(c.Request.Context(), gid)
	if err != nil {
		if srvErrors.IsResourceNotFoundError(err) {
			c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	c.JSON(http.StatusOK, v2.NewApplianceList(appliances))
}

func (h *Handler) DetectAppliances(c *gin.Context, id string) {
	var req v2.ApplianceDetectionRequest

	// The body is optional: omitting it detects all VMs. When a body is present,
	// the schema requires a non-empty filterExpression.
	if err := c.ShouldBindJSON(&req); err != nil && !errors.Is(err, io.EOF) {
		c.JSON(http.StatusBadRequest, gin.H{"error": validationErrorMessage(err)})
		return
	}

	filter := req.FilterExpression

	if filter != "" {
		if _, err := vmfilter.ParseWithDefaultMap([]byte(filter)); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("filter is invalid: %v", err)})
			return
		}
	}

	applianceSvc, err := h.svc.ApplianceService(id)
	if err != nil {
		if srvErrors.IsResourceNotFoundError(err) {
			c.JSON(http.StatusNotFound, gin.H{"error": "collection not found"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	detected, notDetected, err := applianceSvc.Detect(c.Request.Context(), filter)
	if err != nil {
		switch {
		case srvErrors.IsInvalidFilterError(err):
			fallthrough
		case srvErrors.IsNoRulesError(err):
			fallthrough
		case srvErrors.IsInvalidRuleError(err):
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		default:
			zap.S().Errorw("Could not detect appliances", "collectionID", id, "error", err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "internal error"})
			return
		}
	}

	c.JSON(http.StatusOK, v2.NewApplianceDetectionResponse(detected, notDetected))
}
