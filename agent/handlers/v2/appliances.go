package v2

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	v2 "github.com/kubev2v/assisted-migration-agent/agent/api/v2"
	vmfilter "github.com/kubev2v/assisted-migration-agent/internal/filter"
	"github.com/kubev2v/assisted-migration-agent/internal/services"
	srvErrors "github.com/kubev2v/assisted-migration-agent/pkg/errors"
)

// ListAppliances returns detected appliances for a collection.
// (GET /collections/{id}/appliances)
func (h *Handler) ListAppliances(c *gin.Context, id string, params v2.ListAppliancesParams) {
	applianceSvc, err := h.svc.ApplianceService(id)
	if err != nil {
		if srvErrors.IsResourceNotFoundError(err) {
			c.JSON(http.StatusNotFound, gin.H{"error": "collection not found"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	if params.Page != nil && *params.Page < 1 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid page: must be greater than 0"})
		return
	}

	if params.PageSize != nil && *params.PageSize < 1 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid pageSize: must be greater than 0"})
		return
	}

	pg := 1
	if params.Page != nil {
		pg = *params.Page
	}

	ps := defaultPageSize
	if params.PageSize != nil {
		ps = min(*params.PageSize, maxPageSize)
	}

	svcParams := services.ApplianceListParams{
		Limit:  uint64(ps),
		Offset: uint64((pg - 1) * ps),
	}

	if params.Sort != nil {
		for _, value := range *params.Sort {
			parts := strings.SplitN(value, ":", 2)
			if len(parts) != 2 {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid sort format, expected 'field:direction' (e.g., 'name:asc')"})
				return
			}

			field, direction := parts[0], parts[1]

			if _, valid := applianceSortFields[field]; !valid {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid sort field: " + field})
				return
			}

			if direction != "asc" && direction != "desc" {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid sort direction: " + direction + ", must be 'asc' or 'desc'"})
				return
			}

			svcParams.Sort = append(svcParams.Sort, services.SortField{Field: field, Desc: direction == "desc"})
		}
	}

	appliances, total, err := applianceSvc.ListMatchedAppliances(c.Request.Context(), svcParams)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("failed to list appliances: %v", err)})
		return
	}

	pageCount := (total + ps - 1) / ps
	if pageCount < 1 {
		pageCount = 1
	}

	c.JSON(http.StatusOK, v2.NewApplianceList(appliances, total, pg, pageCount))
}

// ListLatestAppliances returns detected appliances for the latest collection.
// (GET /appliances)
func (h *Handler) ListLatestAppliances(c *gin.Context, params v2.ListLatestAppliancesParams) {
	applianceSvc, err := h.svc.LatestApplianceService()
	if err != nil {
		if srvErrors.IsResourceNotFoundError(err) {
			c.JSON(http.StatusNotFound, gin.H{"error": "no collections found"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	if params.Page != nil && *params.Page < 1 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid page: must be greater than 0"})
		return
	}

	if params.PageSize != nil && *params.PageSize < 1 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid pageSize: must be greater than 0"})
		return
	}

	pg := 1
	if params.Page != nil {
		pg = *params.Page
	}

	ps := defaultPageSize
	if params.PageSize != nil {
		ps = min(*params.PageSize, maxPageSize)
	}

	svcParams := services.ApplianceListParams{
		Limit:  uint64(ps),
		Offset: uint64((pg - 1) * ps),
	}

	if params.Sort != nil {
		for _, value := range *params.Sort {
			parts := strings.SplitN(value, ":", 2)
			if len(parts) != 2 {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid sort format, expected 'field:direction' (e.g., 'name:asc')"})
				return
			}

			field, direction := parts[0], parts[1]

			if _, valid := applianceSortFields[field]; !valid {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid sort field: " + field})
				return
			}

			if direction != "asc" && direction != "desc" {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid sort direction: " + direction + ", must be 'asc' or 'desc'"})
				return
			}

			svcParams.Sort = append(svcParams.Sort, services.SortField{Field: field, Desc: direction == "desc"})
		}
	}

	appliances, total, err := applianceSvc.ListMatchedAppliances(c.Request.Context(), svcParams)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("failed to list appliances: %v", err)})
		return
	}

	pageCount := (total + ps - 1) / ps
	if pageCount < 1 {
		pageCount = 1
	}

	c.JSON(http.StatusOK, v2.NewApplianceList(appliances, total, pg, pageCount))
}

// ListGroupAppliances returns detected appliances for a group.
// (GET /groups/{groupId}/appliances)
func (h *Handler) ListGroupAppliances(c *gin.Context, groupId string, params v2.ListGroupAppliancesParams) {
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

	if params.Page != nil && *params.Page < 1 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid page: must be greater than 0"})
		return
	}

	if params.PageSize != nil && *params.PageSize < 1 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid pageSize: must be greater than 0"})
		return
	}

	pg := 1
	if params.Page != nil {
		pg = *params.Page
	}

	ps := defaultPageSize
	if params.PageSize != nil {
		ps = min(*params.PageSize, maxPageSize)
	}

	svcParams := services.ApplianceListParams{
		Limit:  uint64(ps),
		Offset: uint64((pg - 1) * ps),
	}

	if params.Sort != nil {
		for _, value := range *params.Sort {
			parts := strings.SplitN(value, ":", 2)
			if len(parts) != 2 {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid sort format, expected 'field:direction' (e.g., 'name:asc')"})
				return
			}

			field, direction := parts[0], parts[1]

			if _, valid := applianceSortFields[field]; !valid {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid sort field: " + field})
				return
			}

			if direction != "asc" && direction != "desc" {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid sort direction: " + direction + ", must be 'asc' or 'desc'"})
				return
			}

			svcParams.Sort = append(svcParams.Sort, services.SortField{Field: field, Desc: direction == "desc"})
		}
	}

	appliances, total, err := groupSvc.ListAppliances(c.Request.Context(), gid, svcParams)
	if err != nil {
		if srvErrors.IsResourceNotFoundError(err) {
			c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	pageCount := (total + ps - 1) / ps
	if pageCount < 1 {
		pageCount = 1
	}

	c.JSON(http.StatusOK, v2.NewApplianceList(appliances, total, pg, pageCount))
}

// ListRuleEvidences returns the rule verdict counts of the VMs in a collection.
// (GET /collections/{id}/rule-evidences)
func (h *Handler) ListRuleEvidences(c *gin.Context, id string, params v2.ListRuleEvidencesParams) {
	applianceSvc, err := h.svc.ApplianceService(id)
	if err != nil {
		if srvErrors.IsResourceNotFoundError(err) {
			c.JSON(http.StatusNotFound, gin.H{"error": "collection not found"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	pg := 1
	if params.Page != nil && *params.Page > 0 {
		pg = *params.Page
	}

	ps := defaultPageSize
	if params.PageSize != nil && *params.PageSize > 0 {
		ps = min(*params.PageSize, maxPageSize)
	}

	svcParams := services.RuleEvaluationListParams{
		Limit:  uint64(ps),
		Offset: uint64((pg - 1) * ps),
	}

	if params.ByExpression != nil {
		if _, err := vmfilter.ParseWithRuleEvaluationMap([]byte(*params.ByExpression)); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("expression filter is invalid: %v", err)})
			return
		}

		svcParams.Expression = *params.ByExpression
	}

	if params.Sort != nil {
		for _, value := range *params.Sort {
			parts := strings.SplitN(value, ":", 2)
			if len(parts) != 2 {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid sort format, expected 'field:direction' (e.g., 'name:asc')"})
				return
			}

			field, direction := parts[0], parts[1]

			if _, valid := ruleEvaluationSortFields[field]; !valid {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid sort field: " + field})
				return
			}

			if direction != "asc" && direction != "desc" {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid sort direction: " + direction + ", must be 'asc' or 'desc'"})
				return
			}

			svcParams.Sort = append(svcParams.Sort, services.SortField{Field: field, Desc: direction == "desc"})
		}
	}

	page, err := applianceSvc.ListRuleEvaluations(c.Request.Context(), svcParams)
	if err != nil {
		if srvErrors.IsResourceNotFoundError(err) {
			c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	c.JSON(http.StatusOK, v2.NewRuleEvaluationList(page))
}

// ListLatestRuleEvidences returns the rule verdict counts of the VMs in the
// latest collection.
// (GET /appliances/rule-evidences)
func (h *Handler) ListLatestRuleEvidences(c *gin.Context, params v2.ListLatestRuleEvidencesParams) {
	applianceSvc, err := h.svc.LatestApplianceService()
	if err != nil {
		if srvErrors.IsResourceNotFoundError(err) {
			c.JSON(http.StatusNotFound, gin.H{"error": "no collections found"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	pg := 1
	if params.Page != nil && *params.Page > 0 {
		pg = *params.Page
	}

	ps := defaultPageSize
	if params.PageSize != nil && *params.PageSize > 0 {
		ps = min(*params.PageSize, maxPageSize)
	}

	svcParams := services.RuleEvaluationListParams{
		Limit:  uint64(ps),
		Offset: uint64((pg - 1) * ps),
	}

	if params.ByExpression != nil {
		if _, err := vmfilter.ParseWithRuleEvaluationMap([]byte(*params.ByExpression)); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("expression filter is invalid: %v", err)})
			return
		}

		svcParams.Expression = *params.ByExpression
	}

	if params.Sort != nil {
		for _, value := range *params.Sort {
			parts := strings.SplitN(value, ":", 2)
			if len(parts) != 2 {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid sort format, expected 'field:direction' (e.g., 'name:asc')"})
				return
			}

			field, direction := parts[0], parts[1]

			if _, valid := ruleEvaluationSortFields[field]; !valid {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid sort field: " + field})
				return
			}

			if direction != "asc" && direction != "desc" {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid sort direction: " + direction + ", must be 'asc' or 'desc'"})
				return
			}

			svcParams.Sort = append(svcParams.Sort, services.SortField{Field: field, Desc: direction == "desc"})
		}
	}

	page, err := applianceSvc.ListRuleEvaluations(c.Request.Context(), svcParams)
	if err != nil {
		if srvErrors.IsResourceNotFoundError(err) {
			c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	c.JSON(http.StatusOK, v2.NewRuleEvaluationList(page))
}

// GetVMRuleEvidences returns every rule verdict of one VM with the conditions
// behind it.
// (GET /collections/{id}/virtualmachines/{vmId}/rule-evidences)
func (h *Handler) GetVMRuleEvidences(c *gin.Context, id string, vmId string) {
	applianceSvc, err := h.svc.ApplianceService(id)
	if err != nil {
		if srvErrors.IsResourceNotFoundError(err) {
			c.JSON(http.StatusNotFound, gin.H{"error": "collection not found"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	evaluation, err := applianceSvc.GetVMRuleEvaluation(c.Request.Context(), vmId)
	if err != nil {
		if srvErrors.IsResourceNotFoundError(err) {
			c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	c.JSON(http.StatusOK, v2.NewVMRuleEvaluation(evaluation))
}

// GetLatestVirtualMachineRuleEvidences returns every rule verdict of one VM in
// the latest collection with the conditions behind it.
// (GET /appliances/rule-evidences/{vmId})
func (h *Handler) GetLatestVirtualMachineRuleEvidences(c *gin.Context, vmId string) {
	applianceSvc, err := h.svc.LatestApplianceService()
	if err != nil {
		if srvErrors.IsResourceNotFoundError(err) {
			c.JSON(http.StatusNotFound, gin.H{"error": "no collections found"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	evaluation, err := applianceSvc.GetVMRuleEvaluation(c.Request.Context(), vmId)
	if err != nil {
		if srvErrors.IsResourceNotFoundError(err) {
			c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	c.JSON(http.StatusOK, v2.NewVMRuleEvaluation(evaluation))
}

// ListGroupRuleEvidences returns the rule verdict counts of the VMs a group
// matches.
// (GET /groups/{groupId}/rule-evidences)
func (h *Handler) ListGroupRuleEvidences(c *gin.Context, groupId string, params v2.ListGroupRuleEvidencesParams) {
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

	pg := 1
	if params.Page != nil && *params.Page > 0 {
		pg = *params.Page
	}

	ps := defaultPageSize
	if params.PageSize != nil && *params.PageSize > 0 {
		ps = min(*params.PageSize, maxPageSize)
	}

	svcParams := services.RuleEvaluationListParams{
		Limit:  uint64(ps),
		Offset: uint64((pg - 1) * ps),
	}

	if params.ByExpression != nil {
		if _, err := vmfilter.ParseWithRuleEvaluationMap([]byte(*params.ByExpression)); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("expression filter is invalid: %v", err)})
			return
		}

		svcParams.Expression = *params.ByExpression
	}

	if params.Sort != nil {
		for _, value := range *params.Sort {
			parts := strings.SplitN(value, ":", 2)
			if len(parts) != 2 {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid sort format, expected 'field:direction' (e.g., 'name:asc')"})
				return
			}

			field, direction := parts[0], parts[1]

			if _, valid := ruleEvaluationSortFields[field]; !valid {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid sort field: " + field})
				return
			}

			if direction != "asc" && direction != "desc" {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid sort direction: " + direction + ", must be 'asc' or 'desc'"})
				return
			}

			svcParams.Sort = append(svcParams.Sort, services.SortField{Field: field, Desc: direction == "desc"})
		}
	}

	page, err := groupSvc.ListRuleEvaluations(c.Request.Context(), gid, svcParams)
	if err != nil {
		if srvErrors.IsResourceNotFoundError(err) {
			c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	c.JSON(http.StatusOK, v2.NewRuleEvaluationList(page))
}

var applianceSortFields = map[string]struct{}{
	"name":               {},
	"vendor":             {},
	"category":           {},
	"migrationReadiness": {},
	"confidence":         {},
	"vmCount":            {},
	"ruleId":             {},
}

var ruleEvaluationSortFields = map[string]struct{}{
	"name":                 {},
	"totalRuleCount":       {},
	"matchingRuleCount":    {},
	"unmatchedRuleCount":   {},
	"missingDataRuleCount": {},
	"skippedRuleCount":     {},
}
