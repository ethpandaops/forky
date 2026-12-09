package service

import (
	"context"
	"strings"

	"github.com/ethpandaops/forky/internal/db"
)

func (f *ForkChoice) BackfillConsensusClient(ctx context.Context) error {
	// Get all frames that don't have a consensus client
	empty := ""

	filter := &FrameFilter{
		ConsensusClient: &empty,
	}

	frames, err := f.indexer.ListFrameMetadata(ctx, filter.AsDBFilter(), &db.PaginationCursor{
		Limit:   1000,
		Offset:  0,
		OrderBy: "fetched_at DESC",
	})
	if err != nil {
		return err
	}

	for _, frame := range frames {
		frame.ConsensusClient = "unknown"

		if client, ok := labelValue(frame.Labels, "consensus_client_implementation"); ok && client != "" {
			frame.ConsensusClient = client
		}

		f.log.
			WithField("frame_id", frame.ID).
			WithField("consensus_client", frame.ConsensusClient).
			Debug("Backfilling consensus client")

		if err := f.indexer.UpdateFrameMetadata(ctx, frame); err != nil {
			f.log.WithError(err).WithField("frame_id", frame.ID).Error("Failed to update frame metadata")

			continue
		}
	}

	f.log.Debugf("Updated consensus_client on %v frames", len(frames))

	return nil
}

func (f *ForkChoice) BackfillEventSource(ctx context.Context) error {
	// Get all frames that don't have an event source
	empty := ""

	filter := &FrameFilter{
		EventSource: &empty,
	}

	frames, err := f.indexer.ListFrameMetadata(ctx, filter.AsDBFilter(), &db.PaginationCursor{
		Limit:   1000,
		Offset:  0,
		OrderBy: "fetched_at DESC",
	})
	if err != nil {
		return err
	}

	for _, frame := range frames {
		frame.EventSource = db.BeaconNodeEventSource

		if eventName, ok := xatuEventName(frame.Labels); ok {
			frame.EventSource = db.XatuPollingEventSource

			if strings.Contains(eventName, "REORG") {
				frame.EventSource = db.XatuReorgEventEventSource
			}
		}

		f.log.
			WithField("frame_id", frame.ID).
			WithField("event_source", frame.EventSource).
			Debug("Backfilling event_source")

		if err := f.indexer.UpdateFrameMetadata(ctx, frame); err != nil {
			f.log.WithError(err).WithField("frame_id", frame.ID).Error("Failed to update frame metadata")

			continue
		}
	}

	f.log.Debugf("Updated event_source on %v frames", len(frames))

	return nil
}

func labelValue(labels []db.FrameMetadataLabel, key string) (string, bool) {
	for _, label := range labels {
		if name, value, ok := strings.Cut(label.Name, "="); ok && name == key {
			return value, true
		}
	}

	return "", false
}

func xatuEventName(labels []db.FrameMetadataLabel) (string, bool) {
	if name, ok := labelValue(labels, "xatu_event_name"); ok {
		return name, true
	}

	for _, label := range labels {
		if name, ok := strings.CutPrefix(label.Name, "xatu_event_name"); ok && !strings.Contains(name, "=") {
			return name, true
		}
	}

	return "", false
}
