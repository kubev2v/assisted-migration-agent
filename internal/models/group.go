package models

import (
	"time"

	"github.com/google/uuid"
	"github.com/kubev2v/migration-planner/pkg/inventory"
)

// GroupIdentity identifies a group a resource belongs to.
type GroupIdentity struct {
	ID   uuid.UUID
	Name string
}

type Group struct {
	ID          uuid.UUID
	Name        string
	Description string
	Filter      string
	Inventory   *inventory.Inventory
	CreatedAt   time.Time
	UpdatedAt   time.Time
	VmCount     int
}
