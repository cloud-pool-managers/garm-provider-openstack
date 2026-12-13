// Copyright 2026 cloud-pool-managers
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

// Command releasetargets builds and vets the module for every GOOS/GOARCH the
// release script ships.
package main

import (
	"flag"
	"fmt"
	"os"
	"os/exec"

	"github.com/cloudbase/garm-provider-openstack/internal/releasetargets"
)

func main() {
	script := flag.String("script", "scripts/build-static.sh", "release build script to read the platforms from")
	flag.Parse()
	data, err := os.ReadFile(*script)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	targets, err := releasetargets.Parse(string(data))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	failed := 0
	for _, t := range targets {
		for _, argv := range releasetargets.Commands(t) {
			fmt.Printf("== %s\n", releasetargets.Describe(t, argv))
			c := exec.Command(argv[0], argv[1:]...)
			c.Env = append(os.Environ(), releasetargets.Env(t)...)
			c.Stdout, c.Stderr = os.Stdout, os.Stderr
			if err := c.Run(); err != nil {
				fmt.Fprintf(os.Stderr, "FAIL %s: %v\n", releasetargets.Describe(t, argv), err)
				failed++
			}
		}
	}
	if failed > 0 {
		os.Exit(1)
	}
}
