package supervisor

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
)

var errSlackAudience = errors.New("member absent from original Slack delivery")

// A provider replay revalidates the source revision. The first durable capture
// owns the audience, even when the current roster has changed. Only first
// captures join this checkpoint's write, fenced by the absent delivery row.
func (r *reconciliationOwner) writeSlackBatch(ctx context.Context, id assignment.Digest, expect reconstore.Expect, delta reconstore.Delta, require *reconstore.Recipient) error {
	keys := make([]reconstore.RecordKey, 0, len(delta.Fanout))
	for _, batch := range delta.Fanout {
		keys = append(keys, batch.Delivery.Key())
	}
	for attempt := 0; ; attempt++ {
		state, _, err := r.writer.Snapshot(ctx, reconstore.Scope{Records: keys})
		if err != nil {
			return err
		}
		candidate := delta
		candidate.Fanout = nil
		versions := expect
		versions.Records = make(map[reconstore.RecordKey]assignment.Version, len(expect.Records)+len(keys))
		maps.Copy(versions.Records, expect.Records)
		for _, batch := range delta.Fanout {
			key := batch.Delivery.Key()
			row, exists := state.Records[key]
			if !exists {
				versions.Records[key] = 0
				candidate.Fanout = append(candidate.Fanout, batch)
				continue
			}
			prior, ok := row.Value.(reconstore.Delivery)
			if !ok || prior.Delivery != batch.Delivery.Delivery || prior.Proof != batch.Delivery.Proof {
				return reconstore.ErrConflict
			}
			if require != nil && !slices.Contains(prior.Recipients, require.Member) {
				return errSlackAudience
			}
		}
		if len(candidate.Fanout)+len(candidate.Records) == 0 && len(candidate.Reads) == 0 {
			return nil
		}
		err = r.write(ctx, id, versions, candidate)
		if !errors.Is(err, reconstore.ErrConflict) || attempt == 1 {
			return err
		}
		// A sibling scan may have captured the same delivery first. Refresh
		// only the delivery rows. The original scan token still fences coverage.
	}
}

func (e *engine) captureSlack(ctx context.Context, s service, input message) (reconstore.Recipient, error) {
	r := e.reconciliation
	fanout, current, err := e.slackFanout(s, input)
	if err != nil {
		return current, err
	}
	id := reconciliationDigest("slack-fanout", fmt.Sprintf("%x", current.Delivery.Revision), s.Workspace, s.Channel, rootOf(input), input.Ts)
	expect := reconstore.Expect{VersionSet: reconstore.VersionSet{Epoch: r.epoch}}
	err = r.writeSlackBatch(ctx, id, expect, reconstore.Delta{Fanout: []reconstore.Fanout{fanout}}, &current)
	return current, err
}
