package services

import (
	"context"
	"sync"

	"github.com/kubev2v/assisted-migration-agent/pkg/scheduler"

	"github.com/kubev2v/assisted-migration-agent/internal/models"
	"github.com/kubev2v/assisted-migration-agent/pkg/work"
)

type DetectorWorkBuilder interface {
	Build() (work.WorkBuilder[models.DetectorStatus, models.DetectorResult], error)
}

type DetectorService struct {
	ID       string
	mu       sync.Mutex
	pipeline *work.Pipeline[models.DetectorStatus, models.DetectorResult]
	sched    *scheduler.Scheduler[models.DetectorResult]
	done     chan struct{}
	builder  DetectorWorkBuilder
}

func NewDetectorService(builder DetectorWorkBuilder) *DetectorService {
	return &DetectorService{
		builder: builder,
	}
}

func (c *DetectorService) GetStatus() models.DetectorStatus {
	c.mu.Lock()
	p := c.pipeline
	c.mu.Unlock()

	if p != nil {
		result, err := p.Result()
		if err != nil {
			return models.DetectorStatus{ID: c.ID, State: models.DetectorStateError, Error: err}
		}
		if result.Err != nil {
			return models.DetectorStatus{ID: c.ID, State: models.DetectorStateError, Error: result.Err}
		}
		s := p.State()
		s.ID = c.ID
		return s
	}

	return models.DetectorStatus{ID: c.ID, State: models.DetectorStateReady}
}

func (c *DetectorService) IsBusy() bool {
	return c.GetStatus().State == models.DetectorStateDetecting
}

// Detection is best effort, so a start request that arrives while a
// run is active is a no-op instead of an error. This is a deliberate
// break from CollectorService, which rejects a concurrent start.
//
// While both are valid patterns, we think that making detection idempotent,
// match better witht the overall pattern.
// Detection is not trigged manually but after each rule mutation.
// Therefore, if multiple rules are mutated one after the other, the service manager
// will try to start detection every time. Hence, an idempotency makes the logic easier to follow
// without error processing.
func (c *DetectorService) Start(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.done != nil {
		select {
		case <-c.done:
		default:
			return nil
		}
	}

	sched, err := scheduler.NewScheduler[models.DetectorResult](1, 0)
	if err != nil {
		return err
	}

	builder, err := c.builder.Build()
	if err != nil {
		sched.Close()
		return err
	}

	p := work.NewPipeline(sched, builder)
	ticks, err := p.Start()
	if err != nil {
		sched.Close()
		return err
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		for range ticks {
		}
	}()

	c.pipeline = p
	c.sched = sched
	c.done = done
	return nil
}

func (c *DetectorService) Stop() {
	c.mu.Lock()
	p := c.pipeline
	s := c.sched
	done := c.done
	c.pipeline = nil
	c.sched = nil
	c.done = nil
	c.mu.Unlock()

	if p != nil {
		p.Stop()
	}
	if done != nil {
		<-done
	}
	if s != nil {
		s.Close()
	}
}
