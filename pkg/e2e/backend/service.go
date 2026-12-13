package backend

import (
	"go.uber.org/zap"
)

const apiV1SourcesPath = "/api/v1/sources"

// TokenGenerator is a function that generates a JWT token for a given user.
type TokenGenerator func(username, orgID, email string) (string, error)

// PlannerSvc is a planner API client for e2e tests.
type PlannerSvc struct {
	api      *ServiceApi
	tokenGen TokenGenerator
}

// NewPlannerServiceWithOIDC creates a PlannerSvc backed by an OIDC token generator.
// The tokenGen function is typically infraManager.GenerateToken.
func NewPlannerServiceWithOIDC(baseURL string, tokenGen TokenGenerator) *PlannerSvc {
	return &PlannerSvc{
		api:      NewServiceApiWithToken(baseURL, ""),
		tokenGen: tokenGen,
	}
}

// WithAuthUser generates a token for the given user and returns a new PlannerSvc
// that injects that token into all subsequent requests.
// Usage: plannerSvc.WithAuthUser("user", "org", "user@example.com").GetSource(id)
func (s *PlannerSvc) WithAuthUser(username, orgID, email string) *PlannerSvc {
	if s.tokenGen == nil {
		zap.S().Warn("WithAuthUser called without a token generator; requests will have no auth token")
		return s
	}
	token, err := s.tokenGen(username, orgID, email)
	if err != nil {
		zap.S().Errorf("WithAuthUser: failed to generate token: %v", err)
		return s
	}
	return &PlannerSvc{
		api:      NewServiceApiWithToken(s.api.baseURL, token),
		tokenGen: s.tokenGen,
	}
}
