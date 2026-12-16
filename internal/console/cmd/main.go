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

// Command console prints the tail of the Nova console log of one server
// (task cloud:console). Credentials come from the clouds.yaml entry named by
// --cloud, as for osvm, through gophercloud's clientconfig; that library may
// also read OS_* variables of the caller's environment to complete or override
// the entry. This program itself takes no secret on its command line and
// never prints one. Error texts are sanitised and capped before printing.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/gophercloud/gophercloud/v2"
	"github.com/gophercloud/gophercloud/v2/openstack"
	"github.com/gophercloud/utils/v2/openstack/clientconfig"

	"github.com/cloudbase/garm-provider-openstack/internal/console"
)

func main() {
	cloud := flag.String("cloud", "", "clouds.yaml entry to use")
	name := flag.String("name", "", "server name or id")
	lines := flag.Int("lines", console.DefaultLines, fmt.Sprintf("number of log lines (1..%d)", console.MaxLines))
	flag.Parse()

	// Every argument is checked before the first request, authentication included.
	if err := check(*cloud, *name, *lines); err != nil {
		fmt.Fprintln(os.Stderr, "console:", err)
		os.Exit(2)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	c, err := connect(ctx, *cloud)
	if err != nil {
		fmt.Fprintln(os.Stderr, "console: compute client:", console.ErrorText(err))
		os.Exit(1)
	}
	if err := console.Run(ctx, c, *name, *lines, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "console:", console.ErrorText(err))
		os.Exit(1)
	}
}

// connect authenticates exactly as osvm does (fleettools cmd/osvm/main.go:517):
// clientconfig.AuthenticatedClient, then openstack.NewComputeV2. Unlike
// clientconfig.NewServiceClient (requests.go:807, which calls PrepareTLSConfig at
// :843 and so reads the entry's cacert file), it does not load a CA file: a
// clouds.yaml entry whose cacert path is missing does not stop the client. TLS
// verification stays on; nothing here can turn it off.
func connect(ctx context.Context, cloud string) (*gophercloud.ServiceClient, error) {
	opts := &clientconfig.ClientOpts{Cloud: cloud}
	pc, err := clientconfig.AuthenticatedClient(ctx, opts)
	if err != nil {
		return nil, err
	}
	eo := gophercloud.EndpointOpts{}
	if entry, err := clientconfig.GetCloudFromYAML(opts); err == nil {
		eo.Region = entry.RegionName
	}
	return openstack.NewComputeV2(pc, eo)
}

func check(cloud, name string, lines int) error {
	if cloud == "" {
		return fmt.Errorf("--cloud is required")
	}
	if err := console.ValidateName(name); err != nil {
		return err
	}
	return console.ValidateLines(lines)
}
