// Command fleet-admin is the trusted operator fallback when HTTP administration
// is unavailable. It can persist stop or inspect policy; recovery stays behind
// the separate authenticated HTTP surface and Kubernetes reconciliation.
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/ibrahiem9/software-factory-public/internal/safety"
	_ "github.com/lib/pq"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "fleet-admin:", err)
		os.Exit(1)
	}
}
func run() error {
	actor := flag.String("actor", "", "trusted operator identity")
	reason := flag.String("reason", "", "stop reason and evidence")
	flag.Parse()
	if flag.NArg() != 1 || (flag.Arg(0) != "stop" && flag.Arg(0) != "status") {
		return errors.New("usage: fleet-admin -actor <identity> -reason <reason> stop | fleet-admin status")
	}
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		return errors.New("DATABASE_URL required")
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		return err
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	store := &safety.PGStore{DB: db}
	var state safety.State
	if flag.Arg(0) == "stop" {
		state, err = store.Stop(ctx, *actor, *reason)
	} else {
		state, err = store.State(ctx)
	}
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(state)
}
