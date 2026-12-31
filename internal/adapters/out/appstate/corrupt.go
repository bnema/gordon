package appstate

import (
	"context"
	"errors"
	"fmt"

	bolt "go.etcd.io/bbolt"

	"github.com/bnema/gordon/internal/domain"
)

// corruptRecord is a stored record that cannot be decoded. It concerns one app
// unless it is the global checkpoint, which keeps app empty.
type corruptRecord struct {
	app    string
	record string
}

func (e *corruptRecord) Error() string {
	of := ""
	if e.app != "" {
		of = fmt.Sprintf(" of app %q", e.app)
	}
	return fmt.Sprintf("appstate: corrupt %s%s: %v", e.record, of, domain.ErrAppStateCorrupt)
}

func (e *corruptRecord) Unwrap() error { return domain.ErrAppStateCorrupt }

// nameApp adds the app to a corrupt-record error read from its bucket.
func nameApp(app string, err error) error {
	if record, ok := errors.AsType[*corruptRecord](err); ok && record.app == "" && record.record != checkpointRecord {
		record.app = app
	}
	return err
}

// isAppCorrupt reports an error that concerns one app only.
func isAppCorrupt(err error) bool {
	record, ok := errors.AsType[*corruptRecord](err)
	return ok && record.app != ""
}

// viewApp and updateApp run one transaction about one app.
func (s *Store) viewApp(app string, fn func(*bolt.Tx) error) error {
	return nameApp(app, s.db.View(fn))
}

func (s *Store) updateApp(app string, fn func(*bolt.Tx) error) error {
	return nameApp(app, s.db.Update(fn))
}

// requireReadableLocked refuses to start new work on an app with a record that
// cannot be decoded: an unreadable apply intent may be committed, so the
// desired revision read beside it may be outdated.
func requireReadableLocked(bucket *bolt.Bucket) error {
	if bucket == nil {
		return nil
	}
	intents, err := subBucket(bucket, subIntents, false)
	if err != nil {
		return err
	}
	if intents != nil {
		if err := intents.ForEach(func(id, raw []byte) error {
			var intent domain.AppApplyIntent
			return unmarshal(raw, &intent, applyIntentRecord(string(id)))
		}); err != nil {
			return err
		}
	}
	var desired domain.AppDesiredRevision
	if _, err := getRecord(bucket, keyDesired, &desired, "desired"); err != nil {
		return err
	}
	var active domain.AppActive
	if _, err := getRecord(bucket, keyActive, &active, "active"); err != nil {
		return err
	}
	// The effective revisions are read to derive the app's claims.
	if _, err := runningNameClaimsLocked(bucket, active); err != nil {
		return err
	}
	var stop domain.AppStopIntent
	_, err = getRecord(bucket, keyIntent, &stop, "stop intent")
	return err
}

// CheckReadable implements out.AppState.
func (s *Store) CheckReadable(ctx context.Context, app string) error {
	if err := checkCtx(ctx); err != nil {
		return err
	}
	return s.viewApp(app, func(tx *bolt.Tx) error {
		bucket, err := appBucket(tx, app, false)
		if err != nil {
			return err
		}
		return requireReadableLocked(bucket)
	})
}

func applyIntentRecord(id string) string { return "apply intent " + id }
