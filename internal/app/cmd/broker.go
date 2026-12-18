// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// SPDX-License-Identifier: MIT

package cmd

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/hanzoai/git-runner/internal/pkg/broker"
	"github.com/hanzoai/git-runner/internal/pkg/client"
	"github.com/hanzoai/git-runner/internal/pkg/labels"

	"github.com/spf13/cobra"
)

// defaultBrokerAddr is where the runner of the pod finds the broker: the pod's own loopback.
const defaultBrokerAddr = "127.0.0.1:8099"

type brokerArgs struct {
	Host bool
}

// runBroker serves the runner protocol to the runner beside it, as the owner the jobs are
// billed to. It is the only process that holds the owner's runner credential, so the
// runner, and the steps that run as it, hold none. The environment names the forge
// (GIT_INSTANCE_URL, as the runner's own does) and the credential (HANZO_IAM_ISSUER and
// HANZO_IAM_ASSERTION, the file it is in). A pod's broker is for the one job the pod was
// started for (HANZO_RUNNER_JOB); a host's (--host) is for the owner named in GIT_RUNNER_OWNER, under
// the name of GIT_RUNNER_NAME (the host's name when unset), with the labels of GIT_RUNNER_LABELS, and runs as a user of its own, the only one that can read the
// credential file and the only one that can write HANZO_RUNNER_BROKER_STATE, the file that keeps its
// runner's handle across a restart.
func runBroker(ctx context.Context, args *brokerArgs) func(*cobra.Command, []string) error {
	return func(*cobra.Command, []string) error {
		// A host's steps run as the runner's user, so the credential file is the broker's user's alone.
		accountFromEnv := client.AccountFromEnv
		if args.Host {
			accountFromEnv = client.HostAccountFromEnv
		}
		account, err := accountFromEnv()
		if err != nil {
			return err
		}
		var b *broker.Broker
		if args.Host {
			var names []string
			for _, v := range strings.Split(os.Getenv("GIT_RUNNER_LABELS"), ",") {
				if v = strings.TrimSpace(v); v == "" {
					continue
				}
				l, perr := labels.Parse(v)
				if perr != nil {
					return fmt.Errorf("GIT_RUNNER_LABELS %q: %w", v, perr)
				}
				names = append(names, l.Name)
			}
			// The runner's name is the one the runner itself registers under: GIT_RUNNER_NAME, else the host's.
			name := os.Getenv("GIT_RUNNER_NAME")
			if name == "" {
				if name, err = os.Hostname(); err != nil {
					return fmt.Errorf("GIT_RUNNER_NAME is not set and the host has no name: %w", err)
				}
			}
			b, err = broker.NewHost(os.Getenv("GIT_INSTANCE_URL"), account, os.Getenv("GIT_RUNNER_OWNER"), name, names, os.Getenv("HANZO_RUNNER_BROKER_STATE"))
		} else {
			var job int64
			job, err = strconv.ParseInt(os.Getenv("HANZO_RUNNER_JOB"), 10, 64)
			if err != nil || job <= 0 {
				return errors.New("HANZO_RUNNER_JOB is not the id of the job this pod was started for")
			}
			b, err = broker.New(os.Getenv("GIT_INSTANCE_URL"), account, job)
		}
		if err != nil {
			return fmt.Errorf("broker: %w", err)
		}
		addr := os.Getenv("HANZO_RUNNER_BROKER_ADDR")
		if addr == "" {
			addr = defaultBrokerAddr
		}
		host, _, err := net.SplitHostPort(addr)
		if err != nil || net.ParseIP(host) == nil || !net.ParseIP(host).IsLoopback() {
			return fmt.Errorf("HANZO_RUNNER_BROKER_ADDR %q is not a loopback address: only the pod's own runner may reach the broker", addr)
		}
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			return err
		}
		srv := &http.Server{Handler: b, ReadHeaderTimeout: 10 * time.Second}
		go func() {
			<-ctx.Done()
			shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_ = srv.Shutdown(shutdown)
		}()
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	}
}
