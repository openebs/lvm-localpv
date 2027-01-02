/*
Copyright 2021 The OpenEBS Authors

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

package collector

import (
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
)

// TestLvCollectorDescribeCoversCollect verifies that Describe advertises every
// metric that Collect can emit. A checked Prometheus collector (one whose
// Describe sends at least one descriptor) must describe the full set of metrics
// it collects, otherwise the undescribed metrics can be rejected at gather time.
func TestLvCollectorDescribeCoversCollect(t *testing.T) {
	c := NewLvCollector()

	ch := make(chan *prometheus.Desc, 64)
	c.Describe(ch)
	close(ch)

	var described strings.Builder
	for d := range ch {
		described.WriteString(d.String())
		described.WriteString("\n")
	}
	got := described.String()

	// The iops/bps limit metrics are emitted by Collect and so must also be
	// advertised by Describe.
	want := []string{
		"openebs_lv_riops_limit",
		"openebs_lv_wiops_limit",
		"openebs_lv_rbps_limit",
		"openebs_lv_wbps_limit",
	}
	for _, name := range want {
		if !strings.Contains(got, name) {
			t.Errorf("Describe does not advertise %q, but Collect emits it", name)
		}
	}
}
