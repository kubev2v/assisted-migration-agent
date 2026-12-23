package analyzer

import (
	"math"
	"net/http"

	"github.com/gin-gonic/gin"

	v1 "github.com/kubev2v/assisted-migration-agent/analyzer/api/v1"
	"github.com/kubev2v/assisted-migration-agent/internal/services"
	srvErrors "github.com/kubev2v/assisted-migration-agent/pkg/errors"
)

// ListLatestSharedDisks returns shared disks for the latest collection.
// (GET /storage/shared-disks)
func (h *Handler) ListLatestSharedDisks(c *gin.Context, params v1.ListLatestSharedDisksParams) {
	vmSvc, err := h.svc.LatestVirtualMachineService()
	if err != nil {
		if srvErrors.IsResourceNotFoundError(err) {
			c.JSON(http.StatusNotFound, gin.H{"error": "collection not found"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	page, pageSize := params.Page, params.PageSize
	if page != nil && *page < 1 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid page: must be greater than 0"})
		return
	}

	if pageSize != nil && *pageSize < 1 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid pageSize: must be greater than 0"})
		return
	}

	pg, ps := 1, defaultPageSize
	if page != nil {
		pg = *page
	}
	if pageSize != nil {
		ps = min(*pageSize, maxPageSize)
	}

	if pg-1 > math.MaxInt/ps {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid page: offset is too large"})
		return
	}

	svcParams := services.SharedDiskListParams{
		Limit:  uint64(ps),
		Offset: uint64((pg - 1) * ps),
	}
	if params.VcenterId != nil {
		svcParams.VCenterID = *params.VcenterId
	}

	disks, total, err := vmSvc.ListSharedDisks(c.Request.Context(), svcParams)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	entries := make([]v1.DiskInventoryEntry, 0, len(disks))
	for _, disk := range disks {
		entries = append(entries, v1.NewDiskInventoryEntry(disk))
	}

	c.JSON(http.StatusOK, v1.DiskInventoryResponse{Disks: entries, Page: pg, PageCount: max(1, (total+ps-1)/ps), Total: total})
}
