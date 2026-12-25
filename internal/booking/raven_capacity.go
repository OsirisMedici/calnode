package booking

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

var ErrCapacityCommand = errors.New("capacity command changed or replacement is unavailable")

func ravenHostBusy(ctx context.Context, tx *sql.Tx, host, start, end, scope, session string) (bool, error) {
	// A user may be archived after the public host pool was read or while
	// an external calendar check was in flight. Recheck inside every writer.
	var archived bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM users WHERE id=? AND archived_at IS NOT NULL)`, host).Scan(&archived); err != nil || archived {
		return archived, err
	}
	var count int
	err := tx.QueryRowContext(ctx, `SELECT count(*) FROM raven_capacity_items i JOIN raven_capacity_keys k ON k.item_id=i.id WHERE k.capacity_key LIKE 'person:%' AND (k.capacity_key='person:'||? OR EXISTS(SELECT 1 FROM connection_calendars checked JOIN connection_calendars destination ON destination.provider=checked.provider AND destination.account_email=checked.account_email AND destination.calendar_id=checked.calendar_id WHERE checked.user_id=? AND checked.check_conflicts=1 AND destination.user_id=substr(k.capacity_key,8) AND destination.is_destination=1)) AND julianday(i.start_at)<julianday(?) AND julianday(i.end_at)>julianday(?) AND NOT(i.scope=? AND i.session_key=? AND i.start_at=? AND i.end_at=?)`, host, host, end, start, scope, session, start, end).Scan(&count)
	return count > 0, err
}

type CapacityKey struct {
	Key      string `json:"key"`
	Capacity int    `json:"capacity"`
}
type CapacityItem struct {
	ID        string        `json:"id"`
	Session   string        `json:"session"`
	SeatLimit int           `json:"seat_limit"`
	Start     time.Time     `json:"start"`
	End       time.Time     `json:"end"`
	Keys      []CapacityKey `json:"keys"`
}
type CapacityCommand struct {
	ID             string         `json:"command_id"`
	Scope          string         `json:"scope"`
	Replace        []string       `json:"replace"`
	Adopt          []string       `json:"adopt,omitempty"`
	Items          []CapacityItem `json:"items"`
	DryRun         bool           `json:"dry_run"`
	RetainReplaced bool           `json:"retain_replaced,omitempty"`
}
type CapacityResult struct {
	IDs []string `json:"ids"`
}

func (s *Service) ReplayCapacity(ctx context.Context, command CapacityCommand) (CapacityResult, bool, error) {
	result := CapacityResult{IDs: []string{}}
	if command.DryRun {
		return result, false, nil
	}
	var scope, fingerprint, response string
	err := s.db.QueryRowContext(ctx, "SELECT scope,fingerprint,response FROM raven_capacity_commands WHERE command_id=?", command.ID).Scan(&scope, &fingerprint, &response)
	if errors.Is(err, sql.ErrNoRows) {
		return result, false, nil
	}
	if err != nil {
		return result, false, err
	}
	payload, _ := json.Marshal(command)
	sum := sha256.Sum256(payload)
	if scope != command.Scope || fingerprint != hex.EncodeToString(sum[:]) {
		return result, true, ErrCapacityCommand
	}
	err = json.Unmarshal([]byte(response), &result)
	return result, true, err
}

// ReserveCapacity atomically replaces a whole visit. A failed replacement keeps
// every old reservation. Shared class seats use one session identity; resources
// count occupied sessions, while the class's attendee limit counts its items.
func (s *Service) ReserveCapacity(ctx context.Context, command CapacityCommand) (CapacityResult, error) {
	result := CapacityResult{IDs: []string{}}
	if command.ID == "" || len(command.ID) > 150 || command.Scope == "" || len(command.Scope) > 100 || len(command.Items) > 50 || len(command.Replace) > 50 || len(command.Adopt) > 50 {
		return result, ErrCapacityCommand
	}
	payload, _ := json.Marshal(command)
	hash := sha256.Sum256(payload)
	fingerprint := hex.EncodeToString(hash[:])
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return result, err
	}
	defer tx.Rollback()
	if !command.DryRun {
		var oldScope, oldFingerprint, oldResponse string
		err = tx.QueryRowContext(ctx, "SELECT scope,fingerprint,response FROM raven_capacity_commands WHERE command_id=?", command.ID).Scan(&oldScope, &oldFingerprint, &oldResponse)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return result, err
		}
		if err == nil {
			if oldScope != command.Scope || oldFingerprint != fingerprint {
				return result, ErrCapacityCommand
			}
			err = json.Unmarshal([]byte(oldResponse), &result)
			return result, err
		}
	}
	type retainedItem struct {
		id, scope, session, start, end string
		seats                          int
		keys                           []CapacityKey
	}
	retained := []retainedItem{}
	capture := func(id, scope string) error {
		if !command.RetainReplaced || command.DryRun {
			return nil
		}
		old := retainedItem{id: id, scope: scope}
		if err := tx.QueryRowContext(ctx, "SELECT session_key,start_at,end_at,seat_limit FROM raven_capacity_items WHERE id=? AND scope=?", id, scope).Scan(&old.session, &old.start, &old.end, &old.seats); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}
		rows, err := tx.QueryContext(ctx, "SELECT capacity_key,capacity FROM raven_capacity_keys WHERE item_id=?", id)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var key CapacityKey
			if err := rows.Scan(&key.Key, &key.Capacity); err != nil {
				return err
			}
			old.keys = append(old.keys, key)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		retained = append(retained, old)
		return nil
	}
	for _, id := range command.Replace {
		if err = capture(id, command.Scope); err != nil {
			return result, err
		}
		res, e := tx.ExecContext(ctx, "DELETE FROM raven_capacity_items WHERE id=? AND scope=?", id, command.Scope)
		if e != nil {
			return result, e
		}
		n, _ := res.RowsAffected()
		if n != 1 {
			return result, ErrCapacityCommand
		}
	}
	for _, id := range command.Adopt {
		if !strings.HasPrefix(id, "legacy:") {
			return result, ErrCapacityCommand
		}
		if err = capture(id, "raven-native"); err != nil {
			return result, err
		}
		if _, err = tx.ExecContext(ctx, "DELETE FROM raven_capacity_items WHERE id=? AND scope='raven-native'", id); err != nil {
			return result, err
		}
	}
	for _, item := range command.Items {
		legacy := command.Scope == "raven-native"
		limit := 48 * time.Hour
		if legacy {
			limit = 365 * 24 * time.Hour
			if len(command.Items) != 1 || len(command.Replace) > 0 || len(command.Adopt) > 0 || !strings.HasPrefix(item.ID, "legacy:") || len(item.Keys) != 1 || !strings.HasPrefix(item.Keys[0].Key, "person:") {
				return result, ErrCapacityCommand
			}
		}
		if item.ID == "" || len(item.ID) > 150 || item.Session == "" || len(item.Session) > 250 || item.SeatLimit < 1 || item.SeatLimit > 10000 || !item.End.After(item.Start) || item.End.Sub(item.Start) > limit || len(item.Keys) == 0 || len(item.Keys) > 100 {
			return result, ErrCapacityCommand
		}
		start := item.Start.UTC().Format("2006-01-02T15:04:05.000000000Z")
		end := item.End.UTC().Format("2006-01-02T15:04:05.000000000Z")
		var seats int
		if err = tx.QueryRowContext(ctx, "SELECT count(*) FROM raven_capacity_items WHERE scope=? AND session_key=?", command.Scope, item.Session).Scan(&seats); err != nil {
			return result, err
		}
		if seats >= item.SeatLimit {
			return result, ErrDoubleBooked
		}
		for _, key := range item.Keys {
			if key.Capacity < 1 || key.Capacity > 10000 || len(key.Key) > 200 || (!strings.HasPrefix(key.Key, "person:") && !strings.HasPrefix(key.Key, "resource:") && !strings.HasPrefix(key.Key, "event:") && !strings.HasPrefix(key.Key, "calendar-day:")) {
				return result, ErrCapacityCommand
			}
			if !legacy && strings.HasPrefix(key.Key, "person:") {
				reserved, e := ravenHostBusy(ctx, tx, strings.TrimPrefix(key.Key, "person:"), start, end, command.Scope, item.Session)
				if e != nil {
					return result, e
				}
				if reserved {
					return result, ErrDoubleBooked
				}
				busy, e := nativeHostBusy(ctx, tx, strings.TrimPrefix(key.Key, "person:"), start, end, "")
				if e != nil {
					return result, e
				}
				if busy {
					return result, ErrDoubleBooked
				}
			}
			var occupied int
			err = tx.QueryRowContext(ctx, `SELECT count(*) FROM (SELECT DISTINCT i.scope,i.session_key FROM raven_capacity_items i JOIN raven_capacity_keys k ON k.item_id=i.id WHERE k.capacity_key=? AND i.start_at<? AND i.end_at>? AND NOT(i.scope=? AND i.session_key=? AND i.start_at=? AND i.end_at=?))`, key.Key, end, start, command.Scope, item.Session, start, end).Scan(&occupied)
			if strings.HasPrefix(key.Key, "calendar-day:") {
				err = tx.QueryRowContext(ctx, `SELECT count(*) FROM raven_capacity_keys WHERE capacity_key=?`, key.Key).Scan(&occupied)
			}
			if err != nil {
				return result, err
			}
			// Importing an already committed native appointment records reality,
			// including old overlaps. New reservations still conflict with every hold.
			if !legacy && occupied >= key.Capacity {
				return result, ErrDoubleBooked
			}
		}
		var existing int
		if err = tx.QueryRowContext(ctx, "SELECT count(*) FROM raven_capacity_items WHERE id=?", item.ID).Scan(&existing); err != nil {
			return result, err
		}
		if existing != 0 {
			return result, ErrCapacityCommand
		}
		if _, err = tx.ExecContext(ctx, "INSERT INTO raven_capacity_items(id,scope,session_key,seat_limit,start_at,end_at) VALUES(?,?,?,?,?,?)", item.ID, command.Scope, item.Session, item.SeatLimit, start, end); err != nil {
			return result, fmt.Errorf("capacity insert: %w", err)
		}
		for _, key := range item.Keys {
			if _, err = tx.ExecContext(ctx, "INSERT INTO raven_capacity_keys(item_id,capacity_key,capacity) VALUES(?,?,?)", item.ID, key.Key, key.Capacity); err != nil {
				return result, err
			}
		}
		result.IDs = append(result.IDs, item.ID)
	}
	if command.DryRun {
		return result, nil
	}
	response, _ := json.Marshal(result)
	if _, err = tx.ExecContext(ctx, "INSERT INTO raven_capacity_commands(command_id,scope,fingerprint,response) VALUES(?,?,?,?)", command.ID, command.Scope, fingerprint, string(response)); err != nil {
		return result, err
	}
	// Keep the old capacity until Raven has committed the new canonical rows.
	// These holds are deliberately conservative during an interrupted response.
	for _, old := range retained {
		ghost := "pending:" + command.ID + ":" + old.id
		if _, err = tx.ExecContext(ctx, "INSERT INTO raven_capacity_items(id,scope,session_key,seat_limit,start_at,end_at) VALUES(?,?,?,?,?,?)", ghost, old.scope, old.session, old.seats, old.start, old.end); err != nil {
			return result, err
		}
		for _, key := range old.keys {
			if _, err = tx.ExecContext(ctx, "INSERT INTO raven_capacity_keys(item_id,capacity_key,capacity) VALUES(?,?,?)", ghost, key.Key, key.Capacity); err != nil {
				return result, err
			}
		}
		if _, err = tx.ExecContext(ctx, "INSERT INTO raven_capacity_pending(command_id,scope,item_id) VALUES(?,?,?)", command.ID, command.Scope, ghost); err != nil {
			return result, err
		}
	}
	return result, tx.Commit()
}

func (s *Service) CapacityReceipt(ctx context.Context, id, scope string) (bool, bool, error) {
	var savedScope string
	var finalized sql.NullString
	err := s.db.QueryRowContext(ctx, "SELECT scope,finalized_at FROM raven_capacity_commands WHERE command_id=?", id).Scan(&savedScope, &finalized)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	if savedScope != scope {
		return false, false, ErrCapacityCommand
	}
	return true, finalized.Valid, nil
}
func (s *Service) FinalizeCapacity(ctx context.Context, id, scope string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var savedScope string
	if err = tx.QueryRowContext(ctx, "SELECT scope FROM raven_capacity_commands WHERE command_id=?", id).Scan(&savedScope); err != nil {
		return err
	}
	if savedScope != scope {
		return ErrCapacityCommand
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM raven_capacity_items WHERE id IN(SELECT item_id FROM raven_capacity_pending WHERE command_id=? AND scope=?)", id, scope); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "UPDATE raven_capacity_commands SET finalized_at=coalesce(finalized_at,strftime('%Y-%m-%dT%H:%M:%fZ','now')) WHERE command_id=?", id); err != nil {
		return err
	}
	return tx.Commit()
}
