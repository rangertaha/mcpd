package store

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"time"
	"unicode"

	"gorm.io/gorm"
)

// Entry is a piece of context agents keep for a plugin, a plan or
// globally: defaults, conventions, discovered ids. Plans read it with
// ${context.SCOPE.KEY}; the global scope is "_".
//
// Every write bumps Version and is kept in EntryRevision, with its
// author. A Locked entry can be changed only by a human through the CLI.
type Entry struct {
	Scope       string    `json:"scope" gorm:"primaryKey"`
	Key         string    `json:"key" gorm:"primaryKey"`
	Value       JSON      `json:"value" gorm:"type:text;not null"`
	Description string    `json:"description,omitempty"`
	Version     int64     `json:"version" gorm:"not null;default:1"`
	Locked      bool      `json:"locked,omitempty"`
	Author      string    `json:"author,omitempty"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// EntryRevision is a past value of a context entry.
type EntryRevision struct {
	ID        int64     `json:"id" gorm:"primaryKey"`
	Scope     string    `json:"scope" gorm:"not null;index:rev_key"`
	Key       string    `json:"key" gorm:"not null;index:rev_key"`
	Version   int64     `json:"version" gorm:"not null"`
	Value     JSON      `json:"value" gorm:"type:text;not null"` // null for a deletion
	Deleted   bool      `json:"deleted,omitempty" gorm:"not null;default:false"`
	Author    string    `json:"author,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

// GlobalScope is the scope name for context not tied to a plugin or plan.
const GlobalScope = "_"

// MaxEntrySize bounds a context value.
const MaxEntrySize = 64 << 10

// Context write errors.
var (
	ErrConflict = errors.New("version conflict")
	ErrLocked   = errors.New("entry is locked")
)

// credential patterns that do not belong in context.
var credentialRE = regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----|\b(AKIA|ASIA)[0-9A-Z]{16}\b|\bgh[pousr]_[A-Za-z0-9]{36,}\b|\bxox[abpr]-[A-Za-z0-9-]{10,}\b|\beyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\b`)

// PutOptions controls a context write.
type PutOptions struct {
	IfVersion int64 // if non-zero, fail with ErrConflict unless the entry is at this version (-1: must not exist)
	Human     bool  // a human (CLI) write: may change locked entries and set Lock
	Lock      *bool // set or clear the lock (Human only)
}

func scopeOrGlobal(s string) string {
	if s == "" {
		return GlobalScope
	}
	return s
}

// maxEntryName is the longest context scope or key.
const maxEntryName = 256

// checkEntryName refuses an empty, overlong or unprintable context scope
// or key: plans could not refer to it, and people could not read it.
func checkEntryName(what, v string) error {
	if v == "" {
		return fmt.Errorf("context %s is empty", what)
	}
	if len(v) > maxEntryName {
		return fmt.Errorf("context %s is %d characters, limit %d", what, len(v), maxEntryName)
	}
	for _, r := range v {
		if unicode.IsSpace(r) || !unicode.IsPrint(r) {
			return fmt.Errorf("context %s %q: no spaces or control characters", what, v)
		}
	}
	return nil
}

// PutEntry writes a context entry and records the revision.
func (s *Store) PutEntry(ctx context.Context, e Entry, o PutOptions) (Entry, error) {
	e.Scope = scopeOrGlobal(e.Scope)
	if len(e.Value) > MaxEntrySize {
		return e, fmt.Errorf("context %s.%s: value is %d bytes, limit %d", e.Scope, e.Key, len(e.Value), MaxEntrySize)
	}
	if credentialRE.MatchString(string(e.Value)) {
		return e, fmt.Errorf("context %s.%s: value looks like a credential; store it with mcpd secret set instead", e.Scope, e.Key)
	}
	if o.Lock != nil && !o.Human {
		return e, fmt.Errorf("context %s.%s: only the CLI can lock or unlock entries", e.Scope, e.Key)
	}
	var out Entry
	err := s.with(ctx).Transaction(func(tx *gorm.DB) error {
		var cur Entry
		err := tx.Where("scope = ? AND key = ?", e.Scope, e.Key).Take(&cur).Error
		exists := err == nil
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if !exists { // names are checked on creation; older entries stay usable
			if err := checkEntryName("key", e.Key); err != nil {
				return err
			}
			if err := checkEntryName("scope", e.Scope); err != nil {
				return err
			}
		}
		switch {
		case o.IfVersion == -1 && exists:
			return fmt.Errorf("context %s.%s already exists at version %d: %w", e.Scope, e.Key, cur.Version, ErrConflict)
		case o.IfVersion > 0 && (!exists || cur.Version != o.IfVersion):
			return fmt.Errorf("context %s.%s is at version %d, not %d: %w", e.Scope, e.Key, cur.Version, o.IfVersion, ErrConflict)
		case exists && cur.Locked && !o.Human:
			return fmt.Errorf("context %s.%s: %w (mcpd context unlock to change it)", e.Scope, e.Key, ErrLocked)
		}
		out = e
		if exists {
			out.Version = cur.Version + 1
			out.Locked = cur.Locked
			if out.Description == "" {
				out.Description = cur.Description
			}
		} else {
			out.Version = 1
		}
		if o.Lock != nil {
			out.Locked = *o.Lock
		}
		out.UpdatedAt = time.Now().UTC()
		if err := tx.Save(&out).Error; err != nil {
			return err
		}
		return tx.Create(&EntryRevision{Scope: out.Scope, Key: out.Key, Version: out.Version, Value: out.Value, Author: out.Author}).Error
	})
	return out, err
}

// GetEntry returns one context entry.
func (s *Store) GetEntry(ctx context.Context, scope, key string) (Entry, error) {
	scope = scopeOrGlobal(scope)
	var e Entry
	err := s.with(ctx).Where("scope = ? AND key = ?", scope, key).Take(&e).Error
	return e, notFound(err, "context", scope+"."+key)
}

// ListEntries returns context entries in scope ("" for all scopes) whose
// key, value or description contains query.
func (s *Store) ListEntries(ctx context.Context, scope, query string) ([]Entry, error) {
	var out []Entry
	l := like(query)
	q := s.with(ctx).Where(`key LIKE ? ESCAPE '\' OR value LIKE ? ESCAPE '\' OR description LIKE ? ESCAPE '\'`, l, l, l)
	if scope != "" {
		q = q.Where("scope = ?", scope)
	}
	return out, q.Order("scope, key").Find(&out).Error
}

// EntryHistory returns an entry's revisions, newest first.
func (s *Store) EntryHistory(ctx context.Context, scope, key string, limit int) ([]EntryRevision, error) {
	if limit <= 0 {
		limit = 50
	}
	limit = min(limit, maxRuns)
	var out []EntryRevision
	return out, s.with(ctx).Where("scope = ? AND key = ?", scopeOrGlobal(scope), key).Order("id DESC").Limit(limit).Find(&out).Error
}

// DeleteEntry removes a context entry, recording the deletion.
func (s *Store) DeleteEntry(ctx context.Context, scope, key, author string, human bool) error {
	scope = scopeOrGlobal(scope)
	return s.with(ctx).Transaction(func(tx *gorm.DB) error {
		var cur Entry
		if err := tx.Where("scope = ? AND key = ?", scope, key).Take(&cur).Error; err != nil {
			return notFound(err, "context", scope+"."+key)
		}
		if cur.Locked && !human {
			return fmt.Errorf("context %s.%s: %w", scope, key, ErrLocked)
		}
		if err := tx.Delete(&cur).Error; err != nil {
			return err
		}
		return tx.Create(&EntryRevision{Scope: scope, Key: key, Version: cur.Version + 1, Value: "null", Deleted: true, Author: author}).Error
	})
}
