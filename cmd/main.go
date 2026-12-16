/*
Copyright © 2020 The OpenEBS Authors

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"crypto/fips140"
	"flag"
	"fmt"
	"log"
	"os"
	"runtime/debug"
	"time"

	"github.com/spf13/cobra"
	klog "k8s.io/klog/v2"

	"github.com/openebs/lvm-localpv/pkg/driver"
	"github.com/openebs/lvm-localpv/pkg/driver/config"
	"github.com/openebs/lvm-localpv/pkg/lvm"
	"github.com/openebs/lvm-localpv/pkg/version"
)

/*
 * main routine to start the lvm-driver. The same
 * binary is used to controller and agent deployment.
 * they both are differentiated via plugin command line
 * argument. To start the controller, we have to pass
 * --plugin=controller and to start it as agent, we have
 * to pass --plugin=agent.
 */

func main() {
	_ = flag.CommandLine.Parse([]string{})
	var config = config.Default()
	var fipsInfo, supportsFIPS bool

	cmd := &cobra.Command{
		Use:   "lvm-driver",
		Short: "driver for provisioning lvm volume",
		Long: `provisions and deprovisions the volume
		    on the node which has volume group configured.`,
		Run: func(cmd *cobra.Command, args []string) {
			if cmd.Flags().Changed("supports-fips") {
				if err := checkFIPS(supportsFIPS); err != nil {
					_, _ = fmt.Fprintln(os.Stderr, err)
					os.Exit(1)
				}
			}
			if fipsInfo {
				printFIPS()
				return
			}
			run(config)
		},
	}

	cmd.Flags().BoolVar(
		&fipsInfo, "fips-info", false, "Displays the Go FIPS 140-3 mode and Cryptographic Module, and exits",
	)

	cmd.Flags().BoolVar(
		&supportsFIPS, "supports-fips", false,
		"Whether the driver must run in FIPS 140-3 mode, which is set by GODEBUG=fips140: exits with an error "+
			"if its FIPS mode doesn't match. Unset, the FIPS mode isn't checked",
	)

	cmd.Flags().AddGoFlagSet(flag.CommandLine)

	cmd.PersistentFlags().StringVar(
		&config.NodeID, "nodeid", lvm.NodeID, "NodeID to identify the node running this driver",
	)

	cmd.PersistentFlags().StringVar(
		&config.Version, "version", "", "Displays driver version",
	)

	cmd.PersistentFlags().StringVar(
		&config.Endpoint, "endpoint", "unix://csi/csi.sock", "CSI endpoint",
	)

	cmd.PersistentFlags().StringVar(
		&config.DriverName, "name", "local.csi.openebs.io", "Name of this driver",
	)

	cmd.PersistentFlags().StringVar(
		&config.PluginType, "plugin", "csi-plugin", "Type of this driver i.e. controller or node",
	)

	cmd.PersistentFlags().BoolVar(
		&config.SetIOLimits, "setiolimits", false,
		"Whether to set iops, bps rate limit for pods accessing volumes",
	)

	cmd.PersistentFlags().StringVar(
		&config.ContainerRuntime, "container-runtime", "containerd",
		"Whether to set iops, bps rate limit for pods accessing volumes",
	)

	cmd.PersistentFlags().StringVar(
		&config.ListenAddress, "listen-address", "", "The TCP network address where the prometheus metrics endpoint will listen (example: `:9080`). The default is empty string, which means metrics endpoint is disabled.",
	)

	cmd.PersistentFlags().StringVar(
		&config.MetricsPath, "metrics-path", "/metrics", "The HTTP path where prometheus metrics will be exposed. Default is `/metrics`.",
	)

	cmd.PersistentFlags().BoolVar(
		&config.DisableExporterMetrics, "disable-exporter-metrics", true, "Exclude metrics about the exporter itself (process_*, go_*).",
	)

	cmd.PersistentFlags().IntVar(
		&config.KubeAPIQPS, "kube-api-qps", 0, "QPS to use while talking with Kubernetes API server.",
	)

	cmd.PersistentFlags().IntVar(
		&config.KubeAPIBurst, "kube-api-burst", 0, "Burst to allow while talking with Kubernetes API server.",
	)

	config.RIopsLimitPerGB = cmd.PersistentFlags().StringSlice(
		"riops-per-gb", []string{},
		"Read IOPS per GB limit to use for each volume group prefix, "+
			"--riops-per-gb=\"vg1-prefix:100,vg2-prefix:200\"",
	)

	config.WIopsLimitPerGB = cmd.PersistentFlags().StringSlice(
		"wiops-per-gb", []string{},
		"Write IOPS per GB limit to use for each volume group prefix, "+
			"--wiops-per-gb=\"vg1-prefix:100,vg2-prefix:200\"",
	)

	config.RBpsLimitPerGB = cmd.PersistentFlags().StringSlice(
		"rbps-per-gb", []string{},
		"Read BPS per GB limit to use for each volume group prefix, "+
			"--rbps-per-gb=\"vg1-prefix:100,vg2-prefix:200\"",
	)

	config.WBpsLimitPerGB = cmd.PersistentFlags().StringSlice(
		"wbps-per-gb", []string{},
		"Write BPS per GB limit to use for each volume group prefix, "+
			"--wbps-per-gb=\"vg1-prefix:100,vg2-prefix:200\"",
	)

	cmd.PersistentFlags().IntVar(
		&config.NodeControllerPollingInterval, "node-polling-interval", 60, "The interval, in seconds, between node polling.",
	)

	cmd.PersistentFlags().StringVar(
		&config.KubeletDir, "kubelet-dir", "/var/lib/kubelet/", "Kubelet directory provides the operation of volumeAttributesClassName",
	)

	// StringArray and not StringSlice, an mkfs option list is allowed to hold
	// a comma, "-O ^has_journal,^orphan_file", which StringSlice would split
	cmd.PersistentFlags().StringArrayVar(
		&config.DefaultFormatOptions, "default-format-options", nil,
		"Extra mkfs options as <fstype>=<options>, used when the storage class of the volume "+
			"does not set formatOptions. Can be given once per filesystem",
	)

	cmd.PersistentFlags().StringArrayVar(
		&config.ThinPoolCreateArgs, "thin-pool-create-args", nil,
		"Extra lvcreate argument used when the driver creates the thin pool of a volume group. "+
			"Given once per argument, for example --thin-pool-create-args=--chunksize "+
			"--thin-pool-create-args=128k",
	)

	cmd.PersistentFlags().DurationVar(
		&config.SnapshotReadyTimeout, "snapshot-ready-timeout", 30*time.Second,
		"How long CreateSnapshot waits for the node agent to create the snapshot before it "+
			"returns ready_to_use=false and lets the csi-snapshotter retry. Used by the controller only",
	)

	err := cmd.Execute()
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "%s", err.Error())
		os.Exit(1)
	}
}

// goFIPS140 returns the GOFIPS140 build setting, which uniquely identifies the frozen Go Cryptographic Module the
// driver was built with.
func goFIPS140() string {
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, s := range info.Settings {
			if s.Key == "GOFIPS140" {
				return s.Value
			}
		}
	}
	return "not set"
}

// goModuleCMVP maps Go Cryptographic Modules, by their GOFIPS140 build setting, to their CMVP certificates (see
// https://go.dev/doc/security/fips140). It's keyed by the build setting rather than fips140.Version() as only some
// iterations of a version are certified, e.g. v1.26.0 only from Go 1.26.12. The binary can't know these: they are
// assigned by NIST after the module is frozen, so keep this in sync with GOFIPS140 in buildscripts/build.sh.
var goModuleCMVP = map[string]string{
	"v1.0.0-c2097c7c":  "#5247",
	"v1.26.0-cd900eea": "#5581",
}

// cmvp returns the CMVP certificate of the Go Cryptographic Module the driver was built with.
func cmvp() string {
	if c, ok := goModuleCMVP[goFIPS140()]; ok {
		return c
	}
	return "none known"
}

// checkFIPS returns an error if the driver's Go FIPS 140-3 mode isn't the one requested by --supports-fips. The mode
// can't be changed at runtime: it's set on startup by GODEBUG=fips140.
func checkFIPS(enable bool) error {
	if fips140.Enabled() == enable {
		return nil
	}
	if enable {
		return fmt.Errorf("--supports-fips=true, but the driver isn't in FIPS 140-3 mode: set GODEBUG=fips140=on")
	}
	return fmt.Errorf("--supports-fips=false, but the driver is in FIPS 140-3 mode: set GODEBUG=fips140=off")
}

// printFIPS prints the Go FIPS 140-3 mode, and the Go Cryptographic Module the driver was built with.
func printFIPS() {
	fmt.Printf("FIPS 140-3 mode:         %t\n", fips140.Enabled())
	fmt.Printf("FIPS 140-3 enforced:     %t\n", fips140.Enforced())
	fmt.Printf("Go Cryptographic Module: %s (GOFIPS140=%s)\n", fips140.Version(), goFIPS140())
	fmt.Printf("CMVP certificate:        %s\n", cmvp())
}

func run(config *config.Config) {
	if config.Version == "" {
		config.Version = version.Current()
	}

	klog.Infof("LVM Driver Version :- %s - commit :- %s", version.Current(), version.GetGitCommit())
	klog.Infof(
		"FIPS 140-3 mode: %t, enforced: %t, Go Cryptographic Module: %s (GOFIPS140=%s, CMVP certificate: %s)",
		fips140.Enabled(), fips140.Enforced(), fips140.Version(), goFIPS140(), cmvp(),
	)
	klog.Infof(
		"DriverName: %s Plugin: %s EndPoint: %s NodeID: %s SetIOLimits: %v ContainerRuntime: %s RIopsPerGB: %v WIopsPerGB: %v RBpsPerGB: %v WBpsPerGB: %v",
		config.DriverName,
		config.PluginType,
		config.Endpoint,
		config.NodeID,
		config.SetIOLimits,
		config.ContainerRuntime,
		*config.RIopsLimitPerGB,
		*config.WIopsLimitPerGB,
		*config.RBpsLimitPerGB,
		*config.WBpsLimitPerGB,
	)

	if config.SetIOLimits {
		lvm.SetIORateLimits(config)
	}

	lvm.SetQoSValuesConf(config)

	if err := lvm.SetDefaultFormatOptions(config.DefaultFormatOptions); err != nil {
		log.Fatalln(err)
	}

	if len(config.DefaultFormatOptions) > 0 {
		klog.Infof("Default format options: %v", config.DefaultFormatOptions)
	}

	lvm.SetThinPoolCreateArgs(config.ThinPoolCreateArgs)

	if len(config.ThinPoolCreateArgs) > 0 {
		klog.Infof("Thin pool create args: %q", config.ThinPoolCreateArgs)
	}

	err := driver.New(config).Run()
	if err != nil {
		log.Fatalln(err)
	}
	os.Exit(0)
}
