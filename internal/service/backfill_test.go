package service

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ethpandaops/forky/internal/db"
	"github.com/ethpandaops/forky/internal/types"
)

func TestBackfill(t *testing.T) {
	ctx := context.Background()

	indexer, err := db.NewIndexer("forky_test", logrus.New(), db.IndexerConfig{
		DSN:        fmt.Sprintf("file:%s?mode=memory&cache=shared", t.Name()),
		DriverName: "sqlite",
	}, db.DefaultOptions().SetMetricsEnabled(false))
	require.NoError(t, err)

	f := &ForkChoice{indexer: indexer, log: logrus.New()}

	frames := map[string]struct {
		labels          []string
		consensusClient string
		eventSource     string
	}{
		"keys-without-value": {
			labels:          []string{"xatu_event_name", "consensus_client_implementation"},
			consensusClient: "unknown",
			eventSource:     "xatu_polling",
		},
		"event-name-without-separator": {
			labels:          []string{"xatu_event_nameBEACON_API_ETH_V1_DEBUG_FORK_CHOICE", "consensus_client_implementation=teku"},
			consensusClient: "teku",
			eventSource:     "xatu_polling",
		},
		"reorg-event-name-without-separator": {
			labels:          []string{"xatu_event_nameBEACON_API_ETH_V1_DEBUG_FORK_CHOICE_REORG"},
			consensusClient: "unknown",
			eventSource:     "xatu_reorg_event",
		},
		"similar-keys": {
			labels:          []string{"xatu_event_name_v2=BEACON_API_ETH_V1_DEBUG_FORK_CHOICE_REORG", "consensus_client_implementation_version=v1"},
			consensusClient: "unknown",
			eventSource:     "beacon_node",
		},
		"no-labels": {
			consensusClient: "unknown",
			eventSource:     "beacon_node",
		},
		"empty-value": {
			labels:          []string{"consensus_client_implementation="},
			consensusClient: "unknown",
			eventSource:     "beacon_node",
		},
		"xatu-polling": {
			labels:          []string{"consensus_client_implementation=lighthouse", "xatu_event_name=BEACON_API_ETH_V1_DEBUG_FORK_CHOICE"},
			consensusClient: "lighthouse",
			eventSource:     "xatu_polling",
		},
		"xatu-reorg": {
			labels:          []string{"xatu_event_name=BEACON_API_ETH_V1_DEBUG_FORK_CHOICE_REORG", "consensus_client_implementation=prysm=x"},
			consensusClient: "prysm=x",
			eventSource:     "xatu_reorg_event",
		},
	}

	for id, frame := range frames {
		require.NoError(t, indexer.InsertFrameMetadata(ctx, &types.FrameMetadata{
			ID:        id,
			Node:      "node",
			FetchedAt: time.Now(),
			Labels:    frame.labels,
		}))
	}

	require.NoError(t, indexer.EnsureBackfillIndex(ctx))
	require.NoError(t, indexer.EnsureBackfillIndex(ctx))

	require.NoError(t, f.BackfillConsensusClient(ctx))
	require.NoError(t, f.BackfillEventSource(ctx))

	stored, err := indexer.ListFrameMetadata(ctx, &db.FrameFilter{}, &db.PaginationCursor{Limit: 100})
	require.NoError(t, err)
	require.Len(t, stored, len(frames))

	for _, s := range stored {
		metadata := s.AsFrameMetadata()

		assert.Equal(t, frames[s.ID].consensusClient, metadata.ConsensusClient, s.ID)
		assert.Equal(t, frames[s.ID].eventSource, metadata.EventSource, s.ID)
	}
}
