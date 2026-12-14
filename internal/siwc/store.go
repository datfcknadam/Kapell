package siwc

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"
)

type profile struct {
	Subject   string    `json:"subject,omitempty"`
	Email     string    `json:"email,omitempty"`
	IDToken   string    `json:"id_token,omitempty"`
	Access    string    `json:"access_token,omitempty"`
	Refresh   string    `json:"refresh_token,omitempty"`
	Scopes    string    `json:"scope,omitempty"`
	Expires   time.Time `json:"expires_at,omitzero"`
	Reconnect bool      `json:"reconnect,omitempty"`
}

func (p profile) cleared(reconnect bool) profile {
	return profile{Subject: p.Subject, Email: p.Email, Reconnect: reconnect}
}

type record struct {
	Host     string             `json:"ext_agent_host_id"`
	Active   string             `json:"active_client_id"`
	Pending  string             `json:"pending_client_id,omitempty"`
	Profiles map[string]profile `json:"profiles"`
}

const maxRecord = 4 << 20

// Keep reading, refreshing and replacing rotating credentials under one OS lock.
func (c *Client) withRecord(ctx context.Context, fn func(*record, string) error) error {
	if err := os.MkdirAll(c.dir, 0700); err != nil {
		return err
	}
	info, err := os.Lstat(c.dir)
	if err != nil {
		return err
	}
	if !info.IsDir() || !privateMode(info.Mode()) {
		return errors.New("ChatGPT auth directory must be private")
	}
	lock, err := os.OpenFile(filepath.Join(c.dir, ".lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		busy, err := tryLock(lock)
		if err != nil {
			return err
		}
		if !busy {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
	path := filepath.Join(c.dir, "profiles.json")
	r := record{Profiles: make(map[string]profile)}
	if info, err := os.Lstat(path); err == nil {
		if !info.Mode().IsRegular() || !privateMode(info.Mode()) || info.Size() > maxRecord {
			return errors.New("ChatGPT credential record must be a private regular file")
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		data, err = unprotect(data)
		if err != nil {
			return err
		}
		if json.Unmarshal(data, &r) != nil || r.Host == "" || r.Profiles == nil {
			return errors.New("invalid ChatGPT credential record")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return fn(&r, path)
}

func (r *record) save(path string) error {
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	data, err = protect(data)
	if err != nil {
		return err
	}
	if len(data) > maxRecord {
		return errors.New("ChatGPT credential record too large")
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".profiles-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(data)
	if err := errors.Join(writeErr, file.Sync(), file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}
