package main

import (
	"context"
	"fmt"
	"os"

	"github.com/multica-ai/multica/server/internal/daemon/supervisor"
)

func runDaemonWorker(args []string) int {
	if len(args) > 0 {
		fmt.Fprintln(os.Stderr, "daemon worker accepts no positional arguments")
		return 2
	}
	err := supervisor.RunWorker(context.Background(), os.Getenv, supervisor.WorkerCallbacks{
		OnPrepared: func() (supervisor.PreparedInfo, error) {
			return supervisor.PreparedInfo{
				CLIVersion: version,
				CLICommit:  buildCommit,
				Ready:      true,
			}, nil
		},
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}
