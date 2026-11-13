package main

import (
	"time"

	"github.com/zzet/gortex/internal/persistence"
)

type cliEventReader interface {
	CLIEventsSince(time.Time) ([]persistence.CLIEvent, error)
	CLIEventsBySession(string) ([]persistence.CLIEvent, error)
	Close() error
}
