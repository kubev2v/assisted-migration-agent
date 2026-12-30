package vmware

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sync"

	"github.com/vmware/govmomi/fault"
	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/property"
	"github.com/vmware/govmomi/vim25"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/types"
)

const helperISOFile = "inspection-helper.iso"

// ISOCache uploads the helper ISO at most once per datastore during one
// inspection run, and removes every copy when the run ends.
type ISOCache struct {
	c       *vim25.Client
	dc      *object.Datacenter
	agentID string
	upload  func(ctx context.Context, ds *object.Datastore, dsPath string) error

	mu      sync.Mutex
	uploads map[types.ManagedObjectReference]*isoUpload // by datastore
	touched map[string]bool                             // datastore names to clean up
}

type isoUpload struct {
	done chan struct{}
	path string // "[datastore] folder/inspection-helper.iso"
	err  error
}

func NewISOCache(c *vim25.Client, dc *object.Datacenter, agentID string) *ISOCache {
	return &ISOCache{
		c:       c,
		dc:      dc,
		agentID: agentID,
		upload: func(ctx context.Context, ds *object.Datastore, dsPath string) error {
			return ds.UploadFile(ctx, filepath.Join(AssetsDir(), helperISOFile), dsPath, nil)
		},
		uploads: map[types.ManagedObjectReference]*isoUpload{},
		touched: map[string]bool{},
	}
}

func (k *ISOCache) folder() string { return "oma-inspection-" + k.agentID }

// Ensure returns the datastore path of an ISO host can boot a helper from:
// the copy already on one of its datastores, or a new upload to its writable
// datastore with the most free space.
func (k *ISOCache) Ensure(ctx context.Context, host *object.HostSystem) (string, error) {
	var h mo.HostSystem
	if err := host.Properties(ctx, host.Reference(), []string{"datastore"}, &h); err != nil {
		return "", err
	}

	k.mu.Lock()
	var u *isoUpload
	for _, ref := range h.Datastore {
		if u = k.uploads[ref]; u != nil {
			break
		}
	}
	var ds *object.Datastore
	if u == nil {
		var err error
		if ds, err = k.pickDatastore(ctx, host, h.Datastore); err != nil {
			k.mu.Unlock()
			return "", err
		}
		u = &isoUpload{done: make(chan struct{})}
		k.uploads[ds.Reference()] = u
		k.touched[ds.Name()] = true
	}
	k.mu.Unlock()

	if ds != nil {
		u.path, u.err = k.uploadTo(ctx, ds)
		if u.err != nil {
			k.mu.Lock()
			delete(k.uploads, ds.Reference()) // let the next caller retry
			k.mu.Unlock()
		}
		close(u.done)
	}
	select {
	case <-u.done:
		return u.path, u.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func (k *ISOCache) uploadTo(ctx context.Context, ds *object.Datastore) (string, error) {
	dir := fmt.Sprintf("[%s] %s", ds.Name(), k.folder())
	err := object.NewFileManager(k.c).MakeDirectory(ctx, dir, k.dc, true)
	if err != nil && !fault.Is(err, &types.FileAlreadyExists{}) {
		return "", fmt.Errorf("creating %s: %w", dir, err)
	}
	path := k.folder() + "/inspection-helper.iso"
	if err := k.upload(ctx, ds, path); err != nil {
		return "", fmt.Errorf("uploading the helper ISO to %s: %w", ds.Name(), err)
	}
	return ds.Path(path), nil
}

// pickDatastore picks the host's accessible, writable, non-vVol datastore with the most free space.
func (k *ISOCache) pickDatastore(ctx context.Context, host *object.HostSystem, refs []types.ManagedObjectReference) (*object.Datastore, error) {
	var dss []mo.Datastore
	if len(refs) > 0 {
		if err := property.DefaultCollector(k.c).Retrieve(ctx, refs, []string{"name", "summary", "host"}, &dss); err != nil {
			return nil, err
		}
	}
	var best *mo.Datastore
	for i, ds := range dss {
		if !ds.Summary.Accessible || ds.Summary.Type == string(types.HostFileSystemVolumeFileSystemTypeVVOL) {
			continue
		}
		writable := slices.ContainsFunc(ds.Host, func(m types.DatastoreHostMount) bool {
			return m.Key == host.Reference() && m.MountInfo.AccessMode == string(types.HostMountModeReadWrite)
		})
		if writable && (best == nil || ds.Summary.FreeSpace > best.Summary.FreeSpace) {
			best = &dss[i]
		}
	}
	if best == nil {
		return nil, fmt.Errorf("host %s has no writable datastore for the helper ISO", host.Reference().Value)
	}
	ds := object.NewDatastore(k.c, best.Reference())
	// Sets the name and the DatacenterPath the upload URL needs (vCenter returns 404 without dcPath).
	if err := ds.FindInventoryPath(ctx); err != nil {
		return nil, err
	}
	return ds, nil
}

// Cleanup deletes the ISO folder from every datastore this run uploaded to.
// It runs on its own context so a cancelled run still cleans up.
func (k *ISOCache) Cleanup() error {
	ctx, cancel := context.WithTimeout(context.Background(), helperTeardownTTL)
	defer cancel()
	k.mu.Lock()
	defer k.mu.Unlock()

	fm := object.NewFileManager(k.c)
	var errs []error
	for name := range k.touched {
		dir := fmt.Sprintf("[%s] %s", name, k.folder())
		task, err := fm.DeleteDatastoreFile(ctx, dir, k.dc)
		if err == nil {
			err = task.Wait(ctx)
		}
		if err != nil && !fault.Is(err, &types.FileNotFound{}) {
			errs = append(errs, fmt.Errorf("deleting %s: %w", dir, err))
			continue
		}
		delete(k.touched, name)
	}
	k.uploads = map[types.ManagedObjectReference]*isoUpload{}
	return errors.Join(errs...)
}
