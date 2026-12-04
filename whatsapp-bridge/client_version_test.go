package main

import (
	"context"
	"errors"
	"testing"

	whatsmeowStore "go.mau.fi/whatsmeow/store"
)

var (
	refusedVersion = whatsmeowStore.WAVersionContainer{2, 3000, 1}
	newerVersion   = whatsmeowStore.WAVersionContainer{2, 3000, 2}
)

// setClientVersion pins whatsmeow's global client version for one test.
func setClientVersion(t *testing.T, version whatsmeowStore.WAVersionContainer) {
	t.Helper()
	original := whatsmeowStore.GetWAVersion()
	t.Cleanup(func() { whatsmeowStore.SetWAVersion(original) })
	whatsmeowStore.SetWAVersion(version)
}

func fetchedVersion(version whatsmeowStore.WAVersionContainer) clientVersionFetcher {
	return func(context.Context) (*whatsmeowStore.WAVersionContainer, error) {
		return &version, nil
	}
}

func failedFetch(context.Context) (*whatsmeowStore.WAVersionContainer, error) {
	return nil, errors.New("offline")
}

func TestUseLatestClientVersionAppliesTheFetchedVersion(t *testing.T) {
	setClientVersion(t, refusedVersion)

	if err := useLatestClientVersion(fetchedVersion(newerVersion)); err != nil {
		t.Fatal(err)
	}
	if got := whatsmeowStore.GetWAVersion(); got != newerVersion {
		t.Fatalf("version = %v, want %v", got, newerVersion)
	}
}

func TestUseLatestClientVersionKeepsTheVersionWhenTheFetchFails(t *testing.T) {
	setClientVersion(t, refusedVersion)

	if err := useLatestClientVersion(failedFetch); err == nil {
		t.Fatal("want the fetch error")
	}
	if got := whatsmeowStore.GetWAVersion(); got != refusedVersion {
		t.Fatalf("version = %v, want %v", got, refusedVersion)
	}
}

func TestOutdatedRestartDelay(t *testing.T) {
	setClientVersion(t, refusedVersion)

	if got := outdatedRestartDelay(fetchedVersion(newerVersion)); got != 0 {
		t.Fatalf("newer version: delay = %v, want an immediate restart", got)
	}
	if got := outdatedRestartDelay(fetchedVersion(refusedVersion)); got != refusedVersionRetryDelay {
		t.Fatalf("same version: delay = %v, want %v", got, refusedVersionRetryDelay)
	}
	if got := outdatedRestartDelay(failedFetch); got != refusedVersionRetryDelay {
		t.Fatalf("failed fetch: delay = %v, want %v", got, refusedVersionRetryDelay)
	}
}
