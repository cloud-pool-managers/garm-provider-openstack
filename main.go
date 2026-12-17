// Copyright 2023 Cloudbase Solutions SRL
//
//    Licensed under the Apache License, Version 2.0 (the "License"); you may
//    not use this file except in compliance with the License. You may obtain
//    a copy of the License at
//
//         http://www.apache.org/licenses/LICENSE-2.0
//
//    Unless required by applicable law or agreed to in writing, software
//    distributed under the License is distributed on an "AS IS" BASIS, WITHOUT
//    WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the
//    License for the specific language governing permissions and limitations
//    under the License.

package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/cloudbase/garm-provider-common/execution"
	commonExecution "github.com/cloudbase/garm-provider-common/execution/common"

	"github.com/cloudbase/garm-provider-openstack/internal/gccmd"
	"github.com/cloudbase/garm-provider-openstack/provider"
)

var signals = []os.Signal{
	os.Interrupt,
	syscall.SIGTERM,
}

// runGC answers GARM_COMMAND=GarbageCollect. handled is false for any other
// command, which then goes to the garm-provider-common dispatcher.
func runGC(ctx context.Context, getenv func(string) string, stdin io.Reader, stdout, stderr io.Writer, setup gccmd.Setup) (handled bool, code int) {
	if getenv("GARM_COMMAND") != gccmd.Command {
		return false, 0
	}
	if err := gccmd.Run(ctx, getenv, stdin, stdout, setup); err != nil {
		fmt.Fprintf(stderr, "failed to run command: %s\n", err)
		return true, 1
	}
	return true, 0
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), signals...)
	defer stop()

	// GarbageCollect is not part of garm-provider-common's command set; it is
	// answered here, before the dispatcher, and needs no GARM_POOL_ID.
	if handled, code := runGC(ctx, os.Getenv, os.Stdin, os.Stdout, os.Stderr, gccmd.OpenStackSetup); handled {
		if code != 0 {
			os.Exit(code)
		}
		return
	}

	executionEnv, err := execution.GetEnvironment()
	if err != nil {
		//nolint:gocritic
		log.Fatal(err)
	}

	prov, err := provider.NewOpenStackProvider(ctx, executionEnv.ProviderConfigFile, executionEnv.ControllerID)
	if err != nil {
		//nolint:gocritic
		log.Fatal(err)
	}

	result, err := executionEnv.Run(ctx, prov)
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to run command: %s", err)
		//nolint:gocritic
		os.Exit(commonExecution.ResolveErrorToExitCode(err))
	}
	if len(result) > 0 {
		fmt.Fprint(os.Stdout, result)
	}
}
