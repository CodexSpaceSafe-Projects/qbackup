package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"qbackup/internal/cli"
	"qbackup/internal/state"
)

func main() {
	state.PrivateProcess()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	code := cli.Runtime{}.Run(ctx, os.Args[1:])
	stop()
	os.Exit(code)
}
