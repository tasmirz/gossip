package coord

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"time"
)

const (
	maxSyncTaskBytes  = 3 * 1024 * 1024
	maxSyncEventBytes = 2 * 1024 * 1024
	maxSyncFrameBytes = 7 * 1024 * 1024
)

// ProjectSyncFrame is a bounded, authorization-filtered view read from one
// SQLite transaction. SnapshotSequence is the home event high-water mark at
// that transaction's snapshot. NextEventCursor advances only over events the
// caller is allowed to see.
type ProjectSyncFrame struct {
	ContextLinks         []ContextLink  `json:"context_links,omitempty"`
	Plan                 *Plan          `json:"plan,omitempty"`
	Tasks                TaskPage       `json:"tasks"`
	Counts               map[string]int `json:"counts"`
	Events               []Event        `json:"events"`
	EventsAfter          int64          `json:"events_after"`
	NextEventCursor      int64          `json:"next_event_cursor"`
	SnapshotSequence     int64          `json:"snapshot_sequence"`
	HistoryPrunedThrough int64          `json:"history_pruned_through"`
	HomeInstanceID       string         `json:"home_instance_id"`
	EventsMayContinue    bool           `json:"events_may_continue"`
	ResetRequired        bool           `json:"reset_required"`
	InboxMessages          []InboxMessage  `json:"inbox_messages,omitempty"`
	NextInboxCursor        int64           `json:"next_inbox_cursor,omitempty"`
	InboxHasMore           bool            `json:"inbox_has_more,omitempty"`
	LatestMessageHash      string          `json:"latest_message_hash,omitempty"`
	NextIdlePolls          int             `json:"next_idle_polls,omitempty"`
	RecommendedPollSeconds int             `json:"recommended_poll_seconds,omitempty"`
	CheckAfterSeconds      int             `json:"check_after_seconds,omitempty"`
	CheckAfterAt           int64           `json:"check_after_at,omitempty"`
	PeerModes              []PeerMode      `json:"peer_modes,omitempty"`
	RTODueMessages         []RTODueMessage `json:"rto_due_messages,omitempty"`
}

const (
	minPollIntervalSeconds = 30
	maxPollIntervalSeconds = 15 * 60
	idleBackoffThreshold   = 3
)

// RecommendedPollInterval computes dynamic polling backoff for coding agents:
// start at 30s, hold through <3 consecutive idle/no-ack checks, then double
// on the 3rd+ idle check up to a 15-minute (900s) ceiling, resetting to 30s
// immediately on any new message, ack, or event activity.
func RecommendedPollInterval(idlePolls int, hadActivity bool) (nextIdle int, seconds int) {
	if hadActivity {
		return 0, minPollIntervalSeconds
	}
	if idlePolls < 0 {
		idlePolls = 0
	}
	nextIdle = min(idlePolls, math.MaxInt-1) + 1
	seconds = minPollIntervalSeconds
	for poll := idleBackoffThreshold; poll <= nextIdle && seconds < maxPollIntervalSeconds; poll++ {
		seconds = min(2*seconds, maxPollIntervalSeconds)
	}
	return nextIdle, seconds
}

func activePeerCheckAfterTx(ctx context.Context, tx *sql.Tx, project string, actor identity, nowMs int64) (int64, int, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT peer_id, ts, check_after_at FROM (
			SELECT sender AS peer_id, created_at AS ts, check_after_at
			FROM messages
			WHERE project_id=? AND sender<>? AND `+visibleMessageSQL("messages")+`
			UNION ALL
			SELECT ma.principal_id AS peer_id, ma.acknowledged_at AS ts, ma.check_after_at
			FROM message_acknowledgments ma
			JOIN messages ON messages.id=ma.message_id
			WHERE messages.project_id=? AND ma.principal_id<>? AND `+visibleMessageSQL("messages")+`
			UNION ALL
			SELECT principal_id AS peer_id, updated_at AS ts, check_after_at
			FROM peer_modes
			WHERE project_id=? AND principal_id<>? AND check_after_at>0
		)
		ORDER BY ts DESC, check_after_at DESC`,
		project, actor.ID, actor.Role, actor.ID, actor.ID, actor.ID, actor.ID,
		project, actor.ID, actor.Role, actor.ID, actor.ID, actor.ID, actor.ID,
		project, actor.ID,
	)
	if err != nil {
		return 0, 0, err
	}
	defer rows.Close()

	seenPeer := map[string]bool{}
	var earliestAt int64
	for rows.Next() {
		var peerID string
		var ts, checkAt int64
		if err := rows.Scan(&peerID, &ts, &checkAt); err != nil {
			return 0, 0, err
		}
		if seenPeer[peerID] {
			continue
		}
		seenPeer[peerID] = true
		if checkAt > nowMs && (earliestAt == 0 || checkAt < earliestAt) {
			earliestAt = checkAt
		}
	}
	if err := rows.Err(); err != nil {
		return 0, 0, err
	}
	if earliestAt <= nowMs {
		return 0, 0, nil
	}
	secs := int((earliestAt - nowMs + 999) / 1000)
	if secs < 1 {
		secs = 1
	}
	return earliestAt, secs, nil
}

func activeOutboundRTOTx(ctx context.Context, tx *sql.Tx, project, actorID string, nowMs int64) ([]RTODueMessage, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT seq, id, COALESCE(recipient,''), thread_id, subject, created_at, mode, rto_seconds, ttl_seconds, expires_at
		FROM messages
		WHERE project_id=? AND sender=? AND rto_seconds>0
		  AND (expires_at=0 OR expires_at>?)
		  AND NOT EXISTS(
		    SELECT 1 FROM message_acknowledgments ma
		    WHERE ma.message_id=messages.id
		      AND ((messages.recipient IS NOT NULL AND ma.principal_id=messages.recipient)
		        OR (messages.recipient IS NULL AND ma.principal_id<>messages.sender))
		  )
		ORDER BY seq ASC`, project, actorID, nowMs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var due []RTODueMessage
	for rows.Next() {
		var item RTODueMessage
		if err := rows.Scan(&item.Sequence, &item.ID, &item.Recipient, &item.ThreadID, &item.Subject, &item.CreatedAt, &item.Mode, &item.RTOSeconds, &item.TTLSeconds, &item.ExpiresAt); err != nil {
			return nil, err
		}
		item.DueAt = item.CreatedAt + int64(item.RTOSeconds)*1000
		if nowMs >= item.DueAt {
			nextRTO := item.RTOSeconds * 2
			for step := item.RTOSeconds; step > 0 && nowMs >= item.DueAt+int64(step)*1000 && nextRTO < maxPollIntervalSeconds; step *= 2 {
				nextRTO *= 2
			}
			if nextRTO > maxPollIntervalSeconds && item.RTOSeconds <= maxPollIntervalSeconds {
				nextRTO = maxPollIntervalSeconds
			}
			item.NextRTOSeconds = nextRTO
			due = append(due, item)
		}
	}
	return due, rows.Err()
}

// InboxMessage carries a bounded preview; full authorized bodies remain
// available through gossip_read by message reference.
type InboxMessage struct {
	Sequence          int64  `json:"sequence"`
	ID                string `json:"id"`
	Hash              string `json:"hash,omitempty"`
	Sender            string `json:"sender"`
	Recipient         string `json:"recipient,omitempty"`
	ThreadID          string `json:"thread_id"`
	Subject           string `json:"subject"`
	Preview           string `json:"preview"`
	CreatedAt         int64  `json:"created_at"`
	CheckAfterSeconds int    `json:"check_after_seconds,omitempty"`
	CheckAfterAt      int64  `json:"check_after_at,omitempty"`
	Mode              string `json:"mode,omitempty"`
	TTLSeconds        int    `json:"ttl_seconds,omitempty"`
	ExpiresAt         int64  `json:"expires_at,omitempty"`
	RTOSeconds        int    `json:"rto_seconds,omitempty"`
	Expired           bool   `json:"expired,omitempty"`
}

// ProjectReplica records a remote MCP host that has synchronized this project.
// It is a receipt, not an access grant or an authority delegation.
type ProjectReplica struct {
	ProjectID              string `json:"project_id"`
	ReplicaID              string `json:"replica_id"`
	PrincipalID            string `json:"principal_id"`
	CertificateFingerprint string `json:"certificate_fingerprint"`
	FirstSeenAt            int64  `json:"first_seen_at"`
	LastSeenAt             int64  `json:"last_seen_at"`
	LastEventCursor        int64  `json:"last_event_cursor"`
	SnapshotSequence       int64  `json:"snapshot_sequence"`
}

// SyncProject returns a consistent first-page snapshot and a bounded event
// delta. It is a read protocol for reconnecting caches; it does not grant a
// replica authority to accept writes or complete attempts.
func (s *Store) SyncProject(ctx context.Context, project, token string, after int64, limit int) (ProjectSyncFrame, error) {
	return s.syncProject(ctx, project, token, "", "", after, limit, nil, "", false)
}

// SyncInbox combines project snapshot, visible events, and bounded message
// previews in one home transaction for low-token routine check-ins.
func (s *Store) SyncInbox(ctx context.Context, project, token string, eventAfter, messageAfter int64, limit int) (ProjectSyncFrame, error) {
	return s.syncProject(ctx, project, token, "", "", eventAfter, limit, &messageAfter, "", false)
}

// PollInbox reads cursor deltas for the background worker.
func (s *Store) PollInbox(ctx context.Context, project, token string, eventAfter, messageAfter int64, limit int) (ProjectSyncFrame, error) {
	return s.syncProject(ctx, project, token, "", "", eventAfter, limit, &messageAfter, "", true)
}

// SyncInboxSinceHash combines project snapshot, visible events, and bounded
// message previews starting at lastReadHash (1 previous message + newer ones).
func (s *Store) SyncInboxSinceHash(ctx context.Context, project, token string, eventAfter int64, lastReadHash string, limit int) (ProjectSyncFrame, error) {
	zero := int64(0)
	return s.syncProject(ctx, project, token, "", "", eventAfter, limit, &zero, lastReadHash, false)
}

// SyncProjectFromReplica records a receipt in the same transaction as the
// authorized snapshot. The replica identity is bound to one project member
// and one currently granted client certificate.
func (s *Store) SyncProjectFromReplica(ctx context.Context, project, token, replicaID, fingerprint string, after int64, limit int) (ProjectSyncFrame, error) {
	return s.syncProjectFromReplica(ctx, project, token, replicaID, fingerprint, after, limit, nil, "")
}

func (s *Store) SyncInboxFromReplica(ctx context.Context, project, token, replicaID, fingerprint string, eventAfter, messageAfter int64, limit int) (ProjectSyncFrame, error) {
	return s.syncProjectFromReplica(ctx, project, token, replicaID, fingerprint, eventAfter, limit, &messageAfter, "")
}

func (s *Store) SyncInboxFromReplicaSinceHash(ctx context.Context, project, token, replicaID, fingerprint string, eventAfter int64, lastReadHash string, limit int) (ProjectSyncFrame, error) {
	zero := int64(0)
	return s.syncProjectFromReplica(ctx, project, token, replicaID, fingerprint, eventAfter, limit, &zero, lastReadHash)
}

func (s *Store) syncProjectFromReplica(ctx context.Context, project, token, replicaID, fingerprint string, after int64, limit int, messageAfter *int64, lastReadHash string) (ProjectSyncFrame, error) {
	if !strings.HasPrefix(replicaID, "replica_") || len(replicaID) != len("replica_")+32 {
		return ProjectSyncFrame{}, errors.New("invalid replica identity")
	}
	if _, err := hex.DecodeString(strings.TrimPrefix(replicaID, "replica_")); err != nil {
		return ProjectSyncFrame{}, errors.New("invalid replica identity")
	}
	fingerprint, err := NormalizeCertificateFingerprint(fingerprint)
	if err != nil {
		return ProjectSyncFrame{}, err
	}
	return s.syncProject(ctx, project, token, replicaID, fingerprint, after, limit, messageAfter, lastReadHash, false)
}

func (s *Store) syncProject(ctx context.Context, project, token, replicaID, fingerprint string, after int64, limit int, messageAfter *int64, lastReadHash string, backgroundPoll bool) (ProjectSyncFrame, error) {
	frame := ProjectSyncFrame{Tasks: TaskPage{Tasks: []Task{}}, Counts: map[string]int{}, Events: []Event{}, EventsAfter: after, HomeInstanceID: s.instanceID}
	if after < 0 || limit < 1 || limit > 200 {
		return frame, errors.New("invalid sync cursor or limit")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return frame, err
	}
	defer tx.Rollback()
	actor, err := authorizeProjectRead(ctx, tx, project, token)
	if err != nil {
		return frame, err
	}
	if fingerprint != "" {
		var allowed int
		err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM certificate_grants g LEFT JOIN certificate_grant_expirations e ON e.project_id=g.project_id AND e.fingerprint=g.fingerprint WHERE g.project_id=? AND g.fingerprint=? AND (e.expires_at IS NULL OR e.expires_at>?))`, project, fingerprint, time.Now().UnixMilli()).Scan(&allowed)
		if err != nil {
			return frame, err
		}
		if allowed != 1 {
			return frame, ErrUnauthorized
		}
	}
	if replicaID != "" {
		var boundPrincipal, boundFingerprint string
		err = tx.QueryRowContext(ctx, `SELECT principal_id,certificate_fingerprint FROM project_replicas WHERE project_id=? AND replica_id=?`, project, replicaID).Scan(&boundPrincipal, &boundFingerprint)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return frame, err
		}
		if err == nil && (boundPrincipal != actor.ID || boundFingerprint != fingerprint) {
			return frame, ErrConflict
		}
	}
	includeSnapshot := !backgroundPoll && (messageAfter == nil || (after == 0 && *messageAfter == 0 && strings.TrimSpace(lastReadHash) == ""))
	if messageAfter != nil {
		if *messageAfter < 0 {
			return frame, errors.New("invalid inbox message cursor")
		}
		frame.InboxMessages = []InboxMessage{}
		visWhere := `project_id=? AND ` + visibleMessageSQL("messages")
		visArgs := []any{project, actor.Role, actor.ID, actor.ID, actor.ID, actor.ID}
		seqOp := `seq>?`
		seqVal := *messageAfter
		if strings.TrimSpace(lastReadHash) != "" {
			anchorSeq, aErr := resolveVisibleMessageSeqByHashTx(ctx, tx, lastReadHash, visWhere, visArgs)
			if aErr != nil {
				return frame, aErr
			}
			seqOp = `seq>=?`
			seqVal = anchorSeq
		}
		queryArgs := append([]any{project, seqVal}, visArgs[1:]...)
		queryArgs = append(queryArgs, limit+1)
		rows, e := tx.QueryContext(ctx, `SELECT seq,id,sender,COALESCE(recipient,''),thread_id,subject,body,created_at,check_after_seconds,check_after_at,mode,ttl_seconds,expires_at,rto_seconds FROM messages WHERE project_id=? AND `+seqOp+` AND `+visibleMessageSQL("messages")+` ORDER BY seq LIMIT ?`, queryArgs...)
		if e != nil {
			return frame, e
		}
		nowMs := time.Now().UnixMilli()
		for rows.Next() {
			var m InboxMessage
			var body string
			if e = rows.Scan(&m.Sequence, &m.ID, &m.Sender, &m.Recipient, &m.ThreadID, &m.Subject, &body, &m.CreatedAt, &m.CheckAfterSeconds, &m.CheckAfterAt, &m.Mode, &m.TTLSeconds, &m.ExpiresAt, &m.RTOSeconds); e != nil {
				rows.Close()
				return frame, e
			}
			if len(frame.InboxMessages) == limit {
				frame.InboxHasMore = true
				break
			}
			m.Hash = MessageHash(Message{
				Sequence:  m.Sequence,
				ID:        m.ID,
				Sender:    m.Sender,
				Recipient: m.Recipient,
				ThreadID:  m.ThreadID,
				Subject:   m.Subject,
				Body:      body,
				CreatedAt: m.CreatedAt,
			})
			m.Expired = m.ExpiresAt > 0 && nowMs >= m.ExpiresAt
			runes := []rune(body)
			if len(runes) > 240 {
				body = string(runes[:240]) + "…"
			}
			m.Preview = body
			frame.InboxMessages = append(frame.InboxMessages, m)
			frame.NextInboxCursor = m.Sequence
			frame.LatestMessageHash = m.Hash
		}
		if e = rows.Err(); e != nil {
			rows.Close()
			return frame, e
		}
		if e = rows.Close(); e != nil {
			return frame, e
		}
		if len(frame.InboxMessages) == 0 {
			frame.NextInboxCursor = *messageAfter
		}
	}
	if messageAfter != nil && !backgroundPoll {
		nowMs := time.Now().UnixMilli()
		if etaAt, etaSecs, etaErr := activePeerCheckAfterTx(ctx, tx, project, actor, nowMs); etaErr != nil {
			return frame, etaErr
		} else if etaAt > 0 {
			frame.CheckAfterAt = etaAt
			frame.CheckAfterSeconds = etaSecs
		}
		if peerModes, pmErr := listPeerModesTx(ctx, tx, project); pmErr != nil {
			return frame, pmErr
		} else if len(peerModes) > 0 {
			frame.PeerModes = peerModes
		}
		if rtoDue, rtoErr := activeOutboundRTOTx(ctx, tx, project, actor.ID, nowMs); rtoErr != nil {
			return frame, rtoErr
		} else if len(rtoDue) > 0 {
			frame.RTODueMessages = rtoDue
		}
	}

	baseBytes := 1024
	taskBytes := 0
	if includeSnapshot {
		var plan Plan
		err = tx.QueryRowContext(ctx, `SELECT p.revision,p.body,p.author,p.created_at,EXISTS(SELECT 1 FROM plan_acknowledgments a WHERE a.project_id=p.project_id AND a.principal_id=? AND a.revision=p.revision) FROM plans p JOIN projects j ON j.id=p.project_id AND j.plan_revision=p.revision WHERE p.project_id=?`, actor.ID, project).Scan(&plan.Revision, &plan.Body, &plan.Author, &plan.CreatedAt, &plan.Acknowledged)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return frame, err
		}
		if err == nil {
			frame.Plan = &plan
		}
		if frame.Plan != nil {
			encodedPlan, marshalErr := json.Marshal(frame.Plan)
			if marshalErr != nil {
				return frame, marshalErr
			}
			baseBytes += len(encodedPlan)
		}
		if baseBytes >= maxSyncFrameBytes {
			return frame, errors.New("plan exceeds sync transfer size limit")
		}

		rows, err := tx.QueryContext(ctx, `SELECT status,COUNT(*) FROM tasks WHERE project_id=? GROUP BY status`, project)
		if err != nil {
			return frame, err
		}
		for rows.Next() {
			var status string
			var count int
			if err = rows.Scan(&status, &count); err != nil {
				rows.Close()
				return frame, err
			}
			frame.Counts[status] = count
		}
		if err = rows.Err(); err != nil {
			rows.Close()
			return frame, err
		}
		if err = rows.Close(); err != nil {
			return frame, err
		}

		taskRows, err := tx.QueryContext(ctx, `SELECT `+taskColumns+` FROM tasks WHERE project_id=? ORDER BY rowid DESC LIMIT 201`, project)
		if err != nil {
			return frame, err
		}
		for taskRows.Next() {
			task, scanErr := scanTask(taskRows)
			if scanErr != nil {
				taskRows.Close()
				return frame, scanErr
			}
			if len(frame.Tasks.Tasks) == 200 {
				frame.Tasks.NextCursor = frame.Tasks.Tasks[len(frame.Tasks.Tasks)-1].ID
				break
			}
			encodedTask, marshalErr := json.Marshal(task)
			if marshalErr != nil {
				taskRows.Close()
				return frame, marshalErr
			}
			if taskBytes+len(encodedTask) > maxSyncTaskBytes {
				if len(frame.Tasks.Tasks) == 0 {
					taskRows.Close()
					return frame, errors.New("task exceeds sync transfer size limit")
				}
				frame.Tasks.NextCursor = frame.Tasks.Tasks[len(frame.Tasks.Tasks)-1].ID
				break
			}
			frame.Tasks.Tasks = append(frame.Tasks.Tasks, task)
			taskBytes += len(encodedTask)
		}
		if err = taskRows.Err(); err != nil {
			taskRows.Close()
			return frame, err
		}
		if err = taskRows.Close(); err != nil {
			return frame, err
		}
	}
	eventBudget := maxSyncFrameBytes - baseBytes - taskBytes
	if eventBudget > maxSyncEventBytes {
		eventBudget = maxSyncEventBytes
	}
	err = tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq),0) FROM events WHERE project_id=?`, project).Scan(&frame.SnapshotSequence)
	if err != nil {
		return frame, err
	}
	// An explicit retention prune can remove history while leaving the home
	// instance unchanged. A cursor before that watermark cannot safely consume
	// deltas alone; force the adapter to replace cached state from this snapshot.
	err = tx.QueryRowContext(ctx, `SELECT pruned_through FROM event_retention WHERE project_id=?`, project).Scan(&frame.HistoryPrunedThrough)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	if err != nil {
		return frame, err
	}
	if after < frame.HistoryPrunedThrough {
		frame.ResetRequired = true
		frame.EventsAfter = 0
		after = 0
	}
	if after > frame.SnapshotSequence {
		frame.ResetRequired = true
		frame.EventsAfter = 0
		after = 0
	}
	eventRows, err := tx.QueryContext(ctx, `SELECT e.seq,e.actor,e.kind,e.entity_id,e.payload,e.created_at FROM events e WHERE e.project_id=? AND e.seq>? AND e.seq<=?
		AND (?='owner' OR (e.kind NOT LIKE 'certificate.%' AND e.kind<>'dm.inspected'))
		AND (e.kind NOT IN ('message.sent','message.acknowledged') OR EXISTS (
			SELECT 1 FROM messages m WHERE m.id=e.entity_id AND m.project_id=e.project_id
			AND (m.recipient IS NULL OR m.recipient=? OR m.sender=?)))
		ORDER BY e.seq LIMIT ?`, project, after, frame.SnapshotSequence, actor.Role, actor.ID, actor.ID, limit+1)
	if err != nil {
		return frame, err
	}
	eventBytes := 0
	eventByteLimitHit := false
	for eventRows.Next() {
		var event Event
		var payload string
		if err = eventRows.Scan(&event.Sequence, &event.Actor, &event.Kind, &event.EntityID, &payload, &event.CreatedAt); err != nil {
			eventRows.Close()
			return frame, err
		}
		if len(frame.Events) == limit {
			frame.EventsMayContinue = true
			frame.NextEventCursor = frame.Events[len(frame.Events)-1].Sequence
			break
		}
		event.Payload = []byte(payload)
		encodedEvent, marshalErr := json.Marshal(event)
		if marshalErr != nil {
			eventRows.Close()
			return frame, marshalErr
		}
		if eventBytes+len(encodedEvent) > eventBudget {
			if len(frame.Events) == 0 {
				eventRows.Close()
				return frame, errors.New("event exceeds sync transfer size limit")
			}
			frame.EventsMayContinue = true
			frame.NextEventCursor = frame.Events[len(frame.Events)-1].Sequence
			eventByteLimitHit = true
			break
		}
		frame.Events = append(frame.Events, event)
		eventBytes += len(encodedEvent)
	}
	if err = eventRows.Err(); err != nil {
		eventRows.Close()
		return frame, err
	}
	if err = eventRows.Close(); err != nil {
		return frame, err
	}
	if !eventByteLimitHit && !frame.EventsMayContinue {
		frame.NextEventCursor = frame.SnapshotSequence
	}
	if messageAfter != nil && !backgroundPoll && (includeSnapshot || frame.ResetRequired) {
		frame.ContextLinks, err = contextLinksTx(ctx, tx, project, "", "", 100)
		if err != nil {
			return frame, err
		}
	}
	if replicaID != "" {
		now := time.Now().UnixMilli()
		_, err = tx.ExecContext(ctx, `INSERT INTO project_replicas(project_id,replica_id,principal_id,certificate_fingerprint,first_seen_at,last_seen_at,last_event_cursor,snapshot_sequence) VALUES(?,?,?,?,?,?,?,?) ON CONFLICT(project_id,replica_id) DO UPDATE SET last_seen_at=excluded.last_seen_at,last_event_cursor=excluded.last_event_cursor,snapshot_sequence=excluded.snapshot_sequence`, project, replicaID, actor.ID, fingerprint, now, now, frame.NextEventCursor, frame.SnapshotSequence)
		if err != nil {
			return frame, err
		}
	}
	return frame, tx.Commit()
}

// ListProjectReplicas exposes federation receipts to project owners only.
func (s *Store) ListProjectReplicas(ctx context.Context, project, token string) ([]ProjectReplica, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err = authenticate(ctx, tx, project, token, "owner"); err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT project_id,replica_id,principal_id,certificate_fingerprint,first_seen_at,last_seen_at,last_event_cursor,snapshot_sequence FROM project_replicas WHERE project_id=? ORDER BY last_seen_at DESC,replica_id`, project)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	replicas := []ProjectReplica{}
	for rows.Next() {
		var replica ProjectReplica
		if err = rows.Scan(&replica.ProjectID, &replica.ReplicaID, &replica.PrincipalID, &replica.CertificateFingerprint, &replica.FirstSeenAt, &replica.LastSeenAt, &replica.LastEventCursor, &replica.SnapshotSequence); err != nil {
			return nil, err
		}
		replicas = append(replicas, replica)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	return replicas, tx.Commit()
}
