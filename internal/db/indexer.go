package db

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/ethpandaops/go-eth2-client/spec/phase0"
	"github.com/glebarez/sqlite"
	"github.com/sirupsen/logrus"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/plugin/prometheus"

	"github.com/ethpandaops/forky/internal/types"
)

type Indexer struct {
	db      *gorm.DB
	log     logrus.FieldLogger
	metrics *BasicMetrics
	opts    *Options
}

func NewIndexer(namespace string, log logrus.FieldLogger, config IndexerConfig, opts *Options) (*Indexer, error) {
	namespace += "_indexer"

	var db *gorm.DB

	var err error

	switch config.DriverName {
	case "postgres":
		// Leave Config.DriverName empty so the gorm dialect connects via its
		// bundled pgx driver; naming a driver makes gorm call
		// sql.Open("postgres", ...), which requires a separately registered
		// database/sql driver (the old lib/pq blank import this repo no
		// longer has).
		conf := postgres.Config{
			DSN: config.DSN,
		}

		dialect := postgres.New(conf)

		db, err = gorm.Open(dialect, &gorm.Config{})
	case "sqlite":
		db, err = gorm.Open(sqlite.Open(config.DSN), &gorm.Config{})
	default:
		return nil, errors.New("invalid driver name: " + config.DriverName)
	}

	if err != nil {
		return nil, err
	}

	db = db.Session(&gorm.Session{FullSaveAssociations: true})

	if err = db.Use(
		prometheus.New(prometheus.Config{
			DBName:          "forkchoice",
			RefreshInterval: 15,
			StartServer:     false,
		}),
	); err != nil {
		return nil, fmt.Errorf("failed to register prometheus plugin: %w", err)
	}

	err = db.AutoMigrate(&FrameMetadata{})
	if err != nil {
		return nil, fmt.Errorf("failed to auto migrate frame_metadata: %w", err)
	}

	err = db.AutoMigrate(&FrameMetadataLabels{})
	if err != nil {
		return nil, fmt.Errorf("failed to auto migrate frame_metadata_label: %w", err)
	}

	return &Indexer{
		db:      db,
		log:     log.WithField("component", "indexer"),
		metrics: NewBasicMetrics(namespace, config.DriverName, opts.MetricsEnabled),
		opts:    opts,
	}, nil
}

const backfillIndexName = "idx_frame_metadata_backfill"

func (i *Indexer) EnsureBackfillIndex(ctx context.Context) error {
	query := i.db.WithContext(ctx)

	create := "CREATE INDEX %s IF NOT EXISTS " + backfillIndexName +
		" ON frame_metadata (fetched_at) WHERE (event_source = 0 OR consensus_client = '') AND deleted_at IS NULL"

	if query.Name() != "postgres" {
		return query.Exec(fmt.Sprintf(create, "")).Error
	}

	var valid []bool

	if err := query.Raw(
		"SELECT i.indisvalid FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid WHERE c.relname = ?", backfillIndexName,
	).Scan(&valid).Error; err != nil {
		return err
	}

	if len(valid) > 0 && valid[0] {
		return nil
	}

	// An interrupted CREATE INDEX CONCURRENTLY leaves an invalid index behind,
	// which IF NOT EXISTS would keep and the planner would never use.
	if len(valid) > 0 {
		if err := query.Exec("DROP INDEX CONCURRENTLY IF EXISTS " + backfillIndexName).Error; err != nil {
			return err
		}
	}

	return query.Exec(fmt.Sprintf(create, "CONCURRENTLY")).Error
}

func (i *Indexer) InsertFrameMetadata(ctx context.Context, metadata *types.FrameMetadata) error {
	operation := OperationInsertFrameMetadata
	i.metrics.ObserveOperation(operation)

	var f FrameMetadata

	result := i.db.WithContext(ctx).Create(f.FromFrameMetadata(metadata))
	if result.Error != nil {
		i.metrics.ObserveOperationError(operation)
	}

	return result.Error
}

func (i *Indexer) RemoveFrameMetadata(ctx context.Context, id string) error {
	operation := OperationDeleteFrameMetadata

	i.metrics.ObserveOperation(operation)

	result := i.db.WithContext(ctx).Unscoped().Where("id = ?", id).Delete(&FrameMetadata{})

	if result.Error != nil {
		i.metrics.ObserveOperationError(operation)
	}

	return result.Error
}

func (i *Indexer) CountFrameMetadata(ctx context.Context, filter *FrameFilter) (int64, error) {
	operation := OperationCountFrameMetadata

	i.metrics.ObserveOperation(operation)

	var count int64

	query := i.db.WithContext(ctx).Model(&FrameMetadata{})

	// Fetch frames that have ALL labels provided.
	if filter.Labels != nil {
		frameIDs, err := i.getFrameIDsWithLabels(ctx, *filter.Labels, nil, filter.Before, filter.After)
		if err != nil {
			i.metrics.ObserveOperationError(operation)

			return 0, err
		}

		query = query.Where("id IN (?)", frameIDs)
	}

	query, err := filter.ApplyToQuery(query)
	if err != nil {
		i.metrics.ObserveOperationError(operation)

		return 0, err
	}

	result := query.Count(&count)
	if result.Error != nil {
		i.metrics.ObserveOperationError(operation)

		return 0, result.Error
	}

	return count, nil
}

func (i *Indexer) ListFrameMetadata(ctx context.Context, filter *FrameFilter, page *PaginationCursor) ([]*FrameMetadata, error) {
	operation := OperationListFrameMetadata

	i.metrics.ObserveOperation(operation)

	var frames []*FrameMetadata

	query := i.db.WithContext(ctx).Model(&FrameMetadata{})

	// Fetch frames that have ALL labels provided.
	if filter.Labels != nil {
		frameIDs, err := i.getFrameIDsWithLabels(ctx, *filter.Labels, nil, filter.Before, filter.After)
		if err != nil {
			i.metrics.ObserveOperationError(operation)

			return nil, err
		}

		query = query.Where("id IN (?)", frameIDs)
	}

	if page != nil {
		query = page.ApplyOffsetLimit(query)

		query = page.ApplyOrderBy(query)
	}

	query, err := filter.ApplyToQuery(query)
	if err != nil {
		i.metrics.ObserveOperationError(operation)

		return nil, err
	}

	result := query.Preload("Labels").Order("fetched_at ASC").Find(&frames).Limit(1000)
	if result.Error != nil {
		i.metrics.ObserveOperationError(operation)

		return nil, result.Error
	}

	return frames, nil
}

func (i *Indexer) CountNodesWithFrames(ctx context.Context, filter *FrameFilter) (int64, error) {
	operation := OperationCountNodesWithFrames

	i.metrics.ObserveOperation(operation)

	var count int64

	query := i.db.WithContext(ctx).Model(&FrameMetadata{})

	// Fetch frames that have ALL labels provided.
	if filter.Labels != nil {
		frameIDs, err := i.getFrameIDsWithLabels(ctx, *filter.Labels, nil, filter.Before, filter.After)
		if err != nil {
			i.metrics.ObserveOperationError(operation)

			return 0, err
		}

		query = query.Where("id IN (?)", frameIDs)
	}

	query, err := filter.ApplyToQuery(query)
	if err != nil {
		i.metrics.ObserveOperationError(operation)

		return 0, err
	}

	result := query.Distinct("node").Count(&count)
	if result.Error != nil {
		i.metrics.ObserveOperationError(operation)

		return 0, result.Error
	}

	return count, nil
}

func (i *Indexer) ListNodesWithFrames(ctx context.Context, filter *FrameFilter, page *PaginationCursor) ([]string, error) {
	operation := OperationsListNodesWithFrames

	i.metrics.ObserveOperation(operation)

	var nodes []string

	query := i.db.WithContext(ctx).Model(&FrameMetadata{})

	// Fetch frames that have ALL labels provided.
	if filter.Labels != nil {
		frameIDs, err := i.getFrameIDsWithLabels(ctx, *filter.Labels, nil, filter.Before, filter.After)
		if err != nil {
			i.metrics.ObserveOperationError(operation)

			return nil, err
		}

		query = query.Where("id IN (?)", frameIDs)
	}

	query, err := filter.ApplyToQuery(query)
	if err != nil {
		i.metrics.ObserveOperationError(operation)

		return nil, err
	}

	if page != nil {
		query = page.ApplyOffsetLimit(query)
	}

	result := query.Distinct("node").Order("node ASC").Find(&nodes)
	if result.Error != nil {
		i.metrics.ObserveOperationError(operation)

		return nil, result.Error
	}

	return nodes, nil
}

func (i *Indexer) CountSlotsWithFrames(ctx context.Context, filter *FrameFilter) (int64, error) {
	operation := OperationCountSlotsWithFrames

	i.metrics.ObserveOperation(operation)

	var count int64

	query := i.db.WithContext(ctx).Model(&FrameMetadata{})

	// Fetch frames that have ALL labels provided.
	if filter.Labels != nil {
		frameIDs, err := i.getFrameIDsWithLabels(ctx, *filter.Labels, nil, filter.Before, filter.After)
		if err != nil {
			i.metrics.ObserveOperationError(operation)

			return 0, err
		}

		query = query.Where("id IN (?)", frameIDs)
	}

	query, err := filter.ApplyToQuery(query)
	if err != nil {
		i.metrics.ObserveOperationError(operation)

		return 0, err
	}

	result := query.Distinct("wall_clock_slot").Count(&count)
	if result.Error != nil {
		i.metrics.ObserveOperationError(operation)

		return 0, result.Error
	}

	return count, nil
}

func (i *Indexer) ListSlotsWithFrames(ctx context.Context, filter *FrameFilter, page *PaginationCursor) ([]phase0.Slot, error) {
	operation := OperationListSlotsWithFrames

	i.metrics.ObserveOperation(operation)

	var slots []phase0.Slot

	query := i.db.WithContext(ctx).Model(&FrameMetadata{})

	// Fetch frames that have ALL labels provided.
	if filter.Labels != nil {
		frameIDs, err := i.getFrameIDsWithLabels(ctx, *filter.Labels, nil, filter.Before, filter.After)
		if err != nil {
			i.metrics.ObserveOperationError(operation)

			return nil, err
		}

		query = query.Where("id IN (?)", frameIDs)
	}

	query, err := filter.ApplyToQuery(query)
	if err != nil {
		i.metrics.ObserveOperationError(operation)

		return nil, err
	}

	if page != nil {
		query = page.ApplyOffsetLimit(query)
	}

	result := query.Distinct("wall_clock_slot").Order("wall_clock_slot ASC").Find(&slots)
	if result.Error != nil {
		i.metrics.ObserveOperationError(operation)

		return nil, result.Error
	}

	return slots, nil
}

func (i *Indexer) CountEpochsWithFrames(ctx context.Context, filter *FrameFilter) (int64, error) {
	operation := OperationCountEpochsWithFrames

	i.metrics.ObserveOperation(operation)

	var count int64

	query := i.db.WithContext(ctx).Model(&FrameMetadata{})

	// Fetch frames that have ALL labels provided.
	if filter.Labels != nil {
		frameIDs, err := i.getFrameIDsWithLabels(ctx, *filter.Labels, nil, filter.Before, filter.After)
		if err != nil {
			i.metrics.ObserveOperationError(operation)

			return 0, err
		}

		query = query.Where("id IN (?)", frameIDs)
	}

	query, err := filter.ApplyToQuery(query)
	if err != nil {
		i.metrics.ObserveOperationError(operation)

		return 0, err
	}

	result := query.Distinct("wall_clock_epoch").Order("wall_clock_epoch ASC").Count(&count)
	if result.Error != nil {
		i.metrics.ObserveOperationError(operation)

		return 0, result.Error
	}

	return count, nil
}

func (i *Indexer) ListEpochsWithFrames(ctx context.Context, filter *FrameFilter, page *PaginationCursor) ([]phase0.Epoch, error) {
	operation := OperationListEpochsWithFrames

	i.metrics.ObserveOperation(operation)

	var epochs []phase0.Epoch

	query := i.db.WithContext(ctx).Model(&FrameMetadata{})

	// Fetch frames that have ALL labels provided.
	if filter.Labels != nil {
		frameIDs, err := i.getFrameIDsWithLabels(ctx, *filter.Labels, page, filter.Before, filter.After)
		if err != nil {
			i.metrics.ObserveOperationError(operation)

			return nil, err
		}

		query = query.Where("id IN (?)", frameIDs)
	}

	query, err := filter.ApplyToQuery(query)
	if err != nil {
		i.metrics.ObserveOperationError(operation)

		return nil, err
	}

	if page != nil {
		query = page.ApplyOffsetLimit(query)
	}

	result := query.Distinct("wall_clock_epoch").Find(&epochs)
	if result.Error != nil {
		i.metrics.ObserveOperationError(operation)

		return nil, result.Error
	}

	return epochs, nil
}

func (i *Indexer) CountLabelsWithFrames(ctx context.Context, filter *FrameFilter) (int64, error) {
	operation := OperationCountLabelsWithFrames

	i.metrics.ObserveOperation(operation)

	var count int64

	metadata, err := i.ListFrameMetadata(ctx, filter, &PaginationCursor{})
	if err != nil {
		i.metrics.ObserveOperationError(operation)

		return 0, err
	}

	ids := []string{}

	for _, frame := range metadata {
		ids = append(ids, frame.ID)
	}

	query := i.db.WithContext(ctx).Model(&FrameMetadataLabel{}).
		Where("frame_id IN (?)", ids).Group("name")

	result := query.Distinct("name").Order("name ASC").Count(&count)
	if result.Error != nil {
		i.metrics.ObserveOperationError(operation)

		return 0, result.Error
	}

	return count, nil
}

func (i *Indexer) ListLabelsWithFrames(ctx context.Context, filter *FrameFilter, page *PaginationCursor) (FrameMetadataLabels, error) {
	operation := OperationListLabelsWithFrames

	i.metrics.ObserveOperation(operation)

	labels := FrameMetadataLabels{}

	metadata, err := i.ListFrameMetadata(ctx, filter, page)
	if err != nil {
		i.metrics.ObserveOperationError(operation)

		return nil, err
	}

	ids := []string{}

	for _, frame := range metadata {
		ids = append(ids, frame.ID)
	}

	query := i.db.WithContext(ctx).Model(&FrameMetadataLabel{}).
		Where("frame_id IN (?)", ids)

	result := query.Distinct("name").Order("name ASC").Find(&labels)
	if result.Error != nil {
		i.metrics.ObserveOperationError(operation)

		return nil, err
	}

	return labels, nil
}

func (i *Indexer) DeleteFrameMetadata(ctx context.Context, id string) error {
	operation := OperationDeleteFrameMetadata

	i.metrics.ObserveOperation(operation)

	query := i.db.WithContext(ctx)

	result := query.Unscoped().Where("frame_id = ?", id).Delete(&FrameMetadataLabels{})
	if result.Error != nil {
		i.metrics.ObserveOperationError(operation)

		return result.Error
	}

	result = query.Unscoped().Where("id = ?", id).Delete(&FrameMetadata{})
	if result.Error != nil {
		i.metrics.ObserveOperationError(operation)

		return result.Error
	}

	if result.RowsAffected == 0 {
		i.metrics.ObserveOperationError(operation)

		return errors.New("frame_metadata not found")
	}

	return nil
}

func (i *Indexer) DeleteFrameMetadataLabels(ctx context.Context, ids []uint) error {
	operation := OperationDeleteFrameMetadataLabelsByIDs

	i.metrics.ObserveOperation(operation)

	query := i.db.WithContext(ctx)

	result := query.Unscoped().Delete(&FrameMetadataLabels{}, ids)
	if result.Error != nil {
		i.metrics.ObserveOperationError(operation)

		return result.Error
	}

	if result.RowsAffected != int64(len(ids)) {
		i.metrics.ObserveOperationError(operation)

		return fmt.Errorf("not all frame_metadata_labels were found. Expected %v, found %v", len(ids), result.RowsAffected)
	}

	return nil
}

func (i *Indexer) UpdateFrameMetadata(ctx context.Context, metadata *FrameMetadata) error {
	operation := OperationUpdateFrameMetadata

	i.metrics.ObserveOperation(operation)

	query := i.db.WithContext(ctx)

	result := query.Save(metadata)
	if result.Error != nil {
		i.metrics.ObserveOperationError(operation)

		return result.Error
	}

	if result.RowsAffected == 0 {
		i.metrics.ObserveOperationError(operation)

		return errors.New("frame_metadata not found")
	}

	if result.RowsAffected != 1 {
		i.metrics.ObserveOperationError(operation)

		return errors.New("frame_metadata update affected more than one row")
	}

	return nil
}

func (i *Indexer) getFrameIDsWithLabels(ctx context.Context, labels []string, page *PaginationCursor, before, after *time.Time) ([]string, error) {
	frameLabels := []*FrameMetadataLabel{}

	if page == nil {
		page = &PaginationCursor{
			Limit:  30000,
			Offset: 0,
		}
	}

	query := i.db.
		WithContext(ctx).
		Model(&FrameMetadataLabel{}).
		Where("name IN (?)", labels).
		Limit(page.Limit).
		Offset(page.Offset).
		Order("created_at DESC")

	if before != nil {
		query = query.Where("created_at < ?", before)
	}

	if after != nil {
		query = query.Where("created_at > ?", after)
	}

	if err := query.
		Find(&frameLabels).
		Error; err != nil {
		return nil, err
	}

	frameLabelFrameIDs := map[string]int{}
	for _, frameLabel := range frameLabels {
		frameLabelFrameIDs[frameLabel.FrameID]++
	}

	frameIDs := []string{}

	for frameID, count := range frameLabelFrameIDs {
		// Check if the frame has all required labels.
		if len(labels) != count {
			continue
		}

		frameIDs = append(frameIDs, frameID)
	}

	return frameIDs, nil
}
