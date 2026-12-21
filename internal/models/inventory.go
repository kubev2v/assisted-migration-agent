package models

import (
	"time"
)

// Inventory represents inventory data stored in the database.
type Inventory struct {
	VCenterID string
	Data      []byte
	CreatedAt time.Time
	UpdatedAt time.Time
	Filename  *string
}

type VCenterInventory struct {
	Data      []byte
	CreatedAt time.Time
	UpdatedAt time.Time
	Vcenters  map[string]*string
}
