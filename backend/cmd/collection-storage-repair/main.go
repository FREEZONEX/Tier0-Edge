// Local DBA tool: connects only to the explicit UNS_DB_URL and never migrates,
// starts application workers, edits payloads or acknowledges delivery itself.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"time"

	"backend/internal/repo"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func run() error {
	action := flag.String("action", "inspect", "inspect or replay")
	event := flag.String("event-id", "", "original rejected event ID")
	center := flag.String("center-id", "", "expected frozen center ID (required for replay)")
	collection := flag.String("collection-id", "", "expected source Collection ID (required for replay)")
	target := flag.String("target-collection-id", "", "expected target Collection ID (required for replay)")
	operator := flag.String("operator", "", "administrator identity, recorded in audit")
	reason := flag.String("reason", "", "center repair reference/reason, recorded in audit")
	max := flag.Int("max-events", 100, "maximum rows released by this invocation (1..1000)")
	timeout := flag.Duration("timeout", 10*time.Minute, "total wait budget (1s..30m)")
	flag.Parse()
	if *event == "" || flag.NArg() != 0 || (*action != "inspect" && *action != "replay") || *max < 1 || *max > 1000 || *timeout < time.Second || *timeout > 30*time.Minute {
		return errors.New("invalid action, event ID, event limit or timeout")
	}
	if *action == "replay" && (*center == "" || *collection == "" || *target == "" || *operator == "" || *reason == "") {
		return errors.New("replay requires expected center/source/target IDs, operator and reason")
	}
	dsn := os.Getenv("UNS_DB_URL")
	if dsn == "" {
		return errors.New("explicit UNS_DB_URL is required")
	}
	stop, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	ctx, cancelBudget := context.WithTimeout(stop, *timeout)
	defer cancelBudget()
	connection, err := pgx.ParseConfig(dsn)
	if err != nil {
		return errors.New("invalid explicit UNS database configuration")
	}
	connection.ConnectTimeout = 5 * time.Second
	sqlDB := stdlib.OpenDB(*connection)
	defer sqlDB.Close()
	sqlDB.SetMaxOpenConns(1)
	if err = sqlDB.PingContext(ctx); err != nil {
		return errors.New("cannot connect to explicit UNS database within wait budget")
	}
	db, err := gorm.Open(postgres.New(postgres.Config{Conn: sqlDB}), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent), DisableAutomaticPing: true})
	if err != nil {
		return errors.New("cannot initialize explicit UNS database connection")
	}
	output := json.NewEncoder(os.Stdout)
	if *action == "inspect" {
		value, err := repo.InspectCollectionStorageRepair(ctx, db, *event)
		if err != nil {
			return err
		}
		return output.Encode(value)
	}
	policy := repo.CollectionStoragePolicy{CenterID: *center, CollectionID: *collection, TargetCollectionID: *target}
	released := 0
	lastState := ""
	for {
		step, err := repo.ReplayCollectionStorageStep(ctx, db, *event, policy, *operator, *reason, released == 0)
		if err != nil {
			return err
		}
		state := step.State + ":" + step.EventID + ":" + step.BlockerID
		if state != lastState {
			if err = output.Encode(step); err != nil {
				return err
			}
			lastState = state
		}
		switch step.State {
		case "done":
			return nil
		case "blocked", "rejected":
			return fmt.Errorf("repair stopped at %s; inspect event %s and blocker %s", step.State, step.EventID, step.BlockerID)
		case "released":
			released++
			if released >= *max {
				return errors.New("release budget reached; rerun the same root event ID to continue safely")
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("repair wait ended: %w; rerun the same root event ID to continue safely", ctx.Err())
		case <-time.After(time.Second):
		}
	}
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
