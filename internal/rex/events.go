package rex

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"time"
)

const StatusRecordID = "jarvis"

type Status struct {
	State     string
	Kind      string
	Msg       string
	UpdatedAt time.Time
}

type Event interface{ event() }

type SessionDestroyed struct{ Session SessionID }

type StatusChanged struct {
	Session SessionID
	Block   BlockID
	Status  Status
}

type StatusRemoved struct {
	Session SessionID
	Block   BlockID
}

func (SessionDestroyed) event() {}
func (StatusChanged) event()    {}
func (StatusRemoved) event()    {}

func Events(ctx context.Context, onConnected func(), emit func(Event)) error {
	// Block events reach the stream only with --all.
	cmd := exec.CommandContext(ctx, "rex", "events", "--all", "--json", "--autostart=false")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	onConnected()
	r := bufio.NewReader(out)
	for {
		line, err := r.ReadBytes('\n')
		if e, ok := parseEvent(line); ok {
			emit(e)
		}
		if err != nil {
			break
		}
	}
	if err := cmd.Wait(); err != nil {
		return fmt.Errorf("rex events: %w: %s", err, bytes.TrimSpace(stderr.Bytes()))
	}
	return errors.New("rex events: stream ended")
}

func parseEvent(line []byte) (Event, bool) {
	var v struct {
		Type    string `json:"type"`
		Payload struct {
			SessionID SessionID `json:"session_id"`
			Event     struct {
				Type    string `json:"type"`
				Payload struct {
					BlockID BlockID `json:"block_id"`
					Name    string  `json:"name"`
					Payload struct {
						Record record   `json:"record"`
						IDs    []string `json:"ids"`
					} `json:"payload"`
				} `json:"payload"`
			} `json:"event"`
		} `json:"payload"`
	}
	if json.Unmarshal(line, &v) != nil || v.Payload.SessionID == "" {
		return nil, false
	}
	s := v.Payload.SessionID
	if v.Type == "session_destroyed" {
		return SessionDestroyed{s}, true
	}
	if v.Type != "session_event" {
		return nil, false
	}
	b := v.Payload.Event.Payload
	if v.Payload.Event.Type == "block_closed" {
		return StatusRemoved{s, b.BlockID}, true
	}
	if v.Payload.Event.Type != "block_event" {
		return nil, false
	}
	switch b.Name {
	case "program_status_changed":
		if !jarvisRecord(b.Payload.Record) {
			return nil, false
		}
		st, err := b.Payload.Record.status()
		if err != nil {
			return nil, false
		}
		return StatusChanged{s, b.BlockID, st}, true
	case "program_status_removed":
		if slices.Contains(b.Payload.IDs, StatusRecordID) {
			return StatusRemoved{s, b.BlockID}, true
		}
	}
	return nil, false
}

func ProgramStatus(ctx context.Context, session SessionID, block BlockID) (Status, error) {
	return programStatus(ctx, session, block, jarvisRecord)
}

func ClaudeStatus(ctx context.Context, session SessionID, block BlockID) (Status, error) {
	return programStatus(ctx, session, block, claudeRecord)
}

func jarvisRecord(r record) bool { return r.ID == StatusRecordID }

// Claude Code publishes its own status record with no ID.
func claudeRecord(r record) bool { return r.App == "claude-code" }

func programStatus(ctx context.Context, session SessionID, block BlockID, match func(record) bool) (Status, error) {
	out, err := run(ctx, "block", "call", "-s", string(session), "-b", string(block), "program_status", "{}")
	if err != nil {
		return Status{}, err
	}
	return parseProgramStatus(out, match)
}

func parseProgramStatus(out []byte, match func(record) bool) (Status, error) {
	var v struct {
		Records []record `json:"records"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		return Status{}, fmt.Errorf("parse program_status output: %w", err)
	}
	for _, r := range v.Records {
		if match(r) {
			return r.status()
		}
	}
	return Status{}, nil
}

type record struct {
	ID        string `json:"id"`
	App       string `json:"app"`
	State     string `json:"state"`
	Kind      string `json:"kind"`
	Msg       string `json:"msg"`
	UpdatedAt string `json:"updated_at"`
}

func (r record) status() (Status, error) {
	t, err := time.Parse(time.RFC3339Nano, r.UpdatedAt)
	if err != nil {
		return Status{}, fmt.Errorf("parse program status updated_at: %w", err)
	}
	return Status{State: r.State, Kind: r.Kind, Msg: r.Msg, UpdatedAt: t}, nil
}
