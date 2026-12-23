package v2

import (
	"net/http"

	"github.com/gin-gonic/gin"

	v2 "github.com/kubev2v/assisted-migration-agent/agent/api/v2"
	"github.com/kubev2v/assisted-migration-agent/internal/services"
	srvErrors "github.com/kubev2v/assisted-migration-agent/pkg/errors"
)

// ListLatestSharedDisks returns shared disks for the latest collection.
// (GET /storage/shared-disks)
func (h *Handler) ListLatestSharedDisks(c *gin.Context, params v2.ListLatestSharedDisksParams) {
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
		pg = int(*page)
	}
	if pageSize != nil {
		ps = min(int(*pageSize), maxPageSize)
	}

	svcParams := services.SharedDiskListParams{
		Limit:  uint64(ps),
		Offset: uint64((pg - 1) * ps),
	}

	disks, total, err := vmSvc.ListSharedDisks(c.Request.Context(), svcParams)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	entries := make([]v2.DiskInventoryEntry, 0, len(disks))
	for _, disk := range disks {
		entries = append(entries, v2.NewDiskInventoryEntry(disk))
	}

	c.JSON(http.StatusOK, v2.DiskInventoryResponse{Disks: entries, Page: pg, PageCount: max(1, (total+ps-1)/ps), Total: total})
}
