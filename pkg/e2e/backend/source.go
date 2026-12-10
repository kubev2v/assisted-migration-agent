package backend

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path"
	"strings"

	"github.com/google/uuid"
	"github.com/kubev2v/migration-planner/api/v1alpha1"
	"go.uber.org/zap"
)

// CreateSource sends a request to create a new source with the given name
func (s *PlannerSvc) CreateSource(name string) (*v1alpha1.Source, error) {
	zap.S().Infof("[PlannerService] Creating source: %s", name)

	params := &v1alpha1.CreateSourceJSONRequestBody{Name: name}

	reqBody, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}

	res, err := s.api.PostRequest(apiV1SourcesPath, reqBody)
	if err != nil {
		return nil, err
	}

	bodyBytes, err := io.ReadAll(res.Body)
	defer func() { _ = res.Body.Close() }()
	if err != nil {
		return nil, err
	}

	if res.StatusCode != http.StatusCreated {
		return nil, fmt.Errorf("create source failed with status code: %d", res.StatusCode)
	}

	if !strings.Contains(res.Header.Get("Content-Type"), "json") {
		return nil, fmt.Errorf("Content-Type isn't json")
	}

	var dest v1alpha1.Source
	if err := json.Unmarshal(bodyBytes, &dest); err != nil {
		return nil, err
	}

	return &dest, nil
}

// GetSource fetches a single source by UUID
func (s *PlannerSvc) GetSource(id uuid.UUID) (*v1alpha1.Source, error) {
	zap.S().Infof("[PlannerService] Get source: %s", id)
	res, err := s.api.GetRequest(path.Join(apiV1SourcesPath, id.String()))
	if err != nil {
		return nil, err
	}

	bodyBytes, err := io.ReadAll(res.Body)
	defer func() { _ = res.Body.Close() }()
	if err != nil {
		return nil, err
	}

	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("failed to list sources. response status code: %d", res.StatusCode)
	}

	if !strings.Contains(res.Header.Get("Content-Type"), "json") {
		return nil, fmt.Errorf("Content-Type isn't json")
	}

	var dest v1alpha1.Source
	if err := json.Unmarshal(bodyBytes, &dest); err != nil {
		return nil, err
	}

	return &dest, nil
}

// RemoveSource deletes a specific source by UUID
func (s *PlannerSvc) RemoveSource(uuid uuid.UUID) error {
	zap.S().Infof("[PlannerService] Delete source: %s", uuid)
	res, err := s.api.DeleteRequest(path.Join(apiV1SourcesPath, uuid.String()))
	if err != nil {
		return err
	}

	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("failed to delete source with uuid: %s. "+
			"response status code: %d", uuid.String(), res.StatusCode)
	}

	return err
}

// UpdateSource updates the inventory of a specific source
func (s *PlannerSvc) UpdateSource(sourceID uuid.UUID, inventory *v1alpha1.UpdateInventory) error {
	zap.S().Infof("[PlannerService] Update source: %s with agent: %s", sourceID, inventory.AgentId)

	reqBody, err := json.Marshal(inventory)
	if err != nil {
		return err
	}

	res, err := s.api.PutRequest(path.Join(apiV1SourcesPath, sourceID.String(), "inventory"), reqBody)
	if err != nil {
		return err
	}
	defer func() {
		_ = res.Body.Close()
	}()

	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("failed to update source with uuid: %s. "+
			"response status code: %d", sourceID.String(), res.StatusCode)
	}

	return err
}
