package services_test

import (
	"context"
	"errors"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/kubev2v/assisted-migration-agent/internal/models"
	"github.com/kubev2v/assisted-migration-agent/internal/services"
	"github.com/kubev2v/assisted-migration-agent/pkg/work"
)

var _ = Describe("DetectorService", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	It("returns ready before it is started", func() {
		// Given a detector that was never started
		// When its status is read
		// Then it is ready and not busy

		// Arrange
		detector := services.NewDetectorService(&mockDetectorBuilder{
			buildFn: func() work.WorkBuilder[models.DetectorStatus, models.DetectorResult] {
				return &mockDetectorWorkBuilder{}
			},
		})

		// Act
		status := detector.GetStatus()

		// Assert
		Expect(status.State).To(Equal(models.DetectorStateReady))
		Expect(detector.IsBusy()).To(BeFalse())
	})

	It("reports busy while a unit is running and done afterwards", func() {
		// Given a detector whose work unit blocks
		// When the detector starts
		// Then it reports busy until the unit completes, then done

		// Arrange
		gate := make(chan struct{})
		detector := services.NewDetectorService(&mockDetectorBuilder{
			buildFn: func() work.WorkBuilder[models.DetectorStatus, models.DetectorResult] {
				return &mockDetectorWorkBuilder{
					units: []work.WorkUnit[models.DetectorStatus, models.DetectorResult]{
						{
							Status: func() models.DetectorStatus {
								return models.DetectorStatus{State: models.DetectorStateDetecting}
							},
							Work: func(ctx context.Context, result models.DetectorResult) (models.DetectorResult, error) {
								select {
								case <-gate:
									return result, nil
								case <-ctx.Done():
									result.Err = ctx.Err()
									return result, nil
								}
							},
						},
						{
							Status: func() models.DetectorStatus {
								return models.DetectorStatus{State: models.DetectorStateDone}
							},
							Work: func(_ context.Context, result models.DetectorResult) (models.DetectorResult, error) {
								return result, nil
							},
						},
					},
				}
			},
		})
		DeferCleanup(detector.Stop)

		// Act
		Expect(detector.Start(ctx)).To(Succeed())

		// Assert
		Eventually(detector.IsBusy).Should(BeTrue())

		close(gate)

		Eventually(func() models.DetectorStateType {
			return detector.GetStatus().State
		}).Should(Equal(models.DetectorStateDone))
		Expect(detector.IsBusy()).To(BeFalse())
	})

	It("is idempotent when started while running", func() {
		// Given a detector that is already running
		// When it is started again
		// Then the second start is a no-op and the running run is untouched

		// Arrange
		gate := make(chan struct{})
		detector := services.NewDetectorService(&mockDetectorBuilder{
			buildFn: func() work.WorkBuilder[models.DetectorStatus, models.DetectorResult] {
				return &mockDetectorWorkBuilder{
					units: []work.WorkUnit[models.DetectorStatus, models.DetectorResult]{
						{
							Status: func() models.DetectorStatus {
								return models.DetectorStatus{State: models.DetectorStateDetecting}
							},
							Work: func(ctx context.Context, result models.DetectorResult) (models.DetectorResult, error) {
								select {
								case <-gate:
									return result, nil
								case <-ctx.Done():
									result.Err = ctx.Err()
									return result, nil
								}
							},
						},
					},
				}
			},
		})
		DeferCleanup(detector.Stop)
		Expect(detector.Start(ctx)).To(Succeed())
		Eventually(detector.IsBusy).Should(BeTrue())

		// Act
		err := detector.Start(ctx)

		// Assert
		Expect(err).NotTo(HaveOccurred())
		Expect(detector.IsBusy()).To(BeTrue())
	})

	It("stops a running detection", func() {
		// Given a detector that is running
		// When it is stopped
		// Then it is no longer busy and returns to ready

		// Arrange
		gate := make(chan struct{})
		detector := services.NewDetectorService(&mockDetectorBuilder{
			buildFn: func() work.WorkBuilder[models.DetectorStatus, models.DetectorResult] {
				return &mockDetectorWorkBuilder{
					units: []work.WorkUnit[models.DetectorStatus, models.DetectorResult]{
						{
							Status: func() models.DetectorStatus {
								return models.DetectorStatus{State: models.DetectorStateDetecting}
							},
							Work: func(ctx context.Context, result models.DetectorResult) (models.DetectorResult, error) {
								select {
								case <-gate:
									return result, nil
								case <-ctx.Done():
									result.Err = ctx.Err()
									return result, nil
								}
							},
						},
					},
				}
			},
		})
		Expect(detector.Start(ctx)).To(Succeed())
		Eventually(detector.IsBusy).Should(BeTrue())

		// Act
		detector.Stop()

		// Assert
		Expect(detector.IsBusy()).To(BeFalse())
		Expect(detector.GetStatus().State).To(Equal(models.DetectorStateReady))
	})

	It("returns the builder error", func() {
		// Given a detector whose builder fails
		// When the detector starts
		// Then the builder error is returned and the detector stays ready

		// Arrange
		expected := errors.New("build failed")
		detector := services.NewDetectorService(&mockDetectorBuilder{buildErr: expected})

		// Act
		err := detector.Start(ctx)

		// Assert
		Expect(err).To(MatchError(expected))
		Expect(detector.GetStatus().State).To(Equal(models.DetectorStateReady))
	})

	It("starts a new run after the previous one completed", func() {
		// Given a detector that completed a run
		// When it is started again
		// Then it runs a fresh pipeline and reaches done

		// Arrange
		detector := services.NewDetectorService(&mockDetectorBuilder{
			buildFn: func() work.WorkBuilder[models.DetectorStatus, models.DetectorResult] {
				return &mockDetectorWorkBuilder{
					units: []work.WorkUnit[models.DetectorStatus, models.DetectorResult]{
						{
							Status: func() models.DetectorStatus {
								return models.DetectorStatus{State: models.DetectorStateDetecting}
							},
							Work: func(_ context.Context, result models.DetectorResult) (models.DetectorResult, error) {
								return result, nil
							},
						},
						{
							Status: func() models.DetectorStatus {
								return models.DetectorStatus{State: models.DetectorStateDone}
							},
							Work: func(_ context.Context, result models.DetectorResult) (models.DetectorResult, error) {
								return result, nil
							},
						},
					},
				}
			},
		})
		Expect(detector.Start(ctx)).To(Succeed())
		Eventually(func() models.DetectorStateType {
			return detector.GetStatus().State
		}).Should(Equal(models.DetectorStateDone))

		// Act
		Expect(detector.Start(ctx)).To(Succeed())

		// Assert
		Eventually(func() models.DetectorStateType {
			return detector.GetStatus().State
		}).Should(Equal(models.DetectorStateDone))
	})
})

// mockDetectorBuilder implements services.DetectorWorkBuilder.
type mockDetectorBuilder struct {
	buildFn  func() work.WorkBuilder[models.DetectorStatus, models.DetectorResult]
	buildErr error
}

func (b *mockDetectorBuilder) Build() (work.WorkBuilder[models.DetectorStatus, models.DetectorResult], error) {
	if b.buildErr != nil {
		return nil, b.buildErr
	}

	return b.buildFn(), nil
}

// mockDetectorWorkBuilder implements work.WorkBuilder.
type mockDetectorWorkBuilder struct {
	units []work.WorkUnit[models.DetectorStatus, models.DetectorResult]
	idx   int
}

func (b *mockDetectorWorkBuilder) Next() (work.WorkUnit[models.DetectorStatus, models.DetectorResult], bool) {
	if b.idx >= len(b.units) {
		return work.WorkUnit[models.DetectorStatus, models.DetectorResult]{}, false
	}

	unit := b.units[b.idx]
	b.idx++

	return unit, true
}

func (b *mockDetectorWorkBuilder) Finalize(_ context.Context, _ models.DetectorResult) error {
	return nil
}
