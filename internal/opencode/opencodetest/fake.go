// Package opencodetest provides a fake session title resolver for tests.
package opencodetest

import (
	"context"
	"fmt"
	"sync"
)

type FakeResolver struct {
	mu     sync.Mutex
	titles map[string]string
	err    error
	calls  int
}

func NewFakeResolver() *FakeResolver {
	return &FakeResolver{titles: make(map[string]string)}
}

func (f *FakeResolver) Set(sessionID, title string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.titles[sessionID] = title
}

func (f *FakeResolver) SetError(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

func (f *FakeResolver) Calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func (f *FakeResolver) Title(_ context.Context, sessionID string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.err != nil {
		return "", f.err
	}
	title, ok := f.titles[sessionID]
	if !ok || title == "" {
		return "", fmt.Errorf("session %s not found", sessionID)
	}
	return title, nil
}
