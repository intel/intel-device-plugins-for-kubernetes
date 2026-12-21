// Copyright 2017-2023 Intel Corporation. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

import (
	"flag"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"errors"

	"k8s.io/kubelet/pkg/apis/deviceplugin/v1beta1"

	"github.com/intel/intel-device-plugins-for-kubernetes/cmd/gpu_plugin/levelzeroservice"
	dpapi "github.com/intel/intel-device-plugins-for-kubernetes/pkg/deviceplugin"
	cdispec "tags.cncf.io/container-device-interface/specs-go"
)

func init() {
	_ = flag.Set("v", "4") //Enable debug output
}

// mockNotifier implements Notifier interface.
type mockNotifier struct {
	scanDone         chan bool
	i915Count        int
	xeCount          int
	dxgCount         int
	i915monitorCount int
	xeMonitorCount   int
	gpuMonitorCount  int
}

// deviceTreesEqual compares device trees with DeviceInfo.Equal, as
// reflect.DeepEqual is unreliable for the protobuf fields in DeviceInfo.
func deviceTreesEqual(a, b dpapi.DeviceTree) bool {
	if len(a) != len(b) {
		return false
	}

	for devType, devs := range a {
		otherDevs, ok := b[devType]
		if !ok || len(devs) != len(otherDevs) {
			return false
		}

		for id, info := range devs {
			other, ok := otherDevs[id]
			if !ok || !info.Equal(other) {
				return false
			}
		}
	}

	return true
}

// Notify stops plugin Scan.
func (n *mockNotifier) Notify(newDeviceTree dpapi.DeviceTree) {
	n.xeCount = len(newDeviceTree[deviceTypeXe])
	n.xeMonitorCount = len(newDeviceTree[deviceTypeXe+monitorSuffix])
	n.i915Count = len(newDeviceTree[deviceTypeI915])
	n.dxgCount = len(newDeviceTree[deviceTypeDxg])
	n.i915monitorCount = len(newDeviceTree[deviceTypeDefault+monitorSuffix])
	n.gpuMonitorCount = len(newDeviceTree[monitorResourceCombined])

	n.scanDone <- true
}

type mockL0Service struct {
	indices  []uint32
	memSize  uint64
	healthy  bool
	failTemp bool
	fail     bool
}

func (m *mockL0Service) Run(keep bool) {
}
func (m *mockL0Service) Stop() {
}
func (m *mockL0Service) GetIntelIndices() ([]uint32, error) {
	if m.fail {
		return m.indices, fmt.Errorf("error, error")
	}

	return m.indices, nil
}
func (m *mockL0Service) GetDeviceHealth(bdfAddress string) (levelzeroservice.DeviceHealth, error) {
	if m.fail {
		return levelzeroservice.DeviceHealth{}, fmt.Errorf("error, error")
	}

	return levelzeroservice.DeviceHealth{Memory: m.healthy, Bus: m.healthy, SoC: m.healthy}, nil
}
func (m *mockL0Service) GetDeviceTemperature(bdfAddress string) (levelzeroservice.DeviceTemperature, error) {
	if m.fail || m.failTemp {
		return levelzeroservice.DeviceTemperature{}, fmt.Errorf("error, error")
	}

	return levelzeroservice.DeviceTemperature{Global: 35.0, GPU: 35.0, Memory: 35.0}, nil
}
func (m *mockL0Service) GetDeviceMemoryAmount(bdfAddress string) (uint64, error) {
	if m.fail {
		return m.memSize, fmt.Errorf("error, error")
	}

	return m.memSize, nil
}

type TestCaseDetails struct {
	// possible mock l0 service
	l0mock levelzeroservice.LevelzeroService
	// test-case environment
	pciAddresses map[string]string
	sysfsfiles   map[string][]byte
	symlinkfiles map[string]string
	name         string
	sysfsdirs    []string
	devfsdirs    []string
	// how plugin should interpret it
	options cliOptions
	// what the result should be (i915)
	expectedI915Devs     int
	expectedI915Monitors int
	// what the result should be (dxg)
	expectedDxgDevs int
	// what the result should be (xe)
	expectedXeDevs     int
	expectedXeMonitors int
	// what the result should be (single/combined monitoring)
	expectedGpuMonitors int
}

func createTestFiles(root string, tc TestCaseDetails) (string, string, error) {
	// The test case details assume sysfs and devfs to include the class/drm and dri subdirectories.
	sysfs := path.Join(root, "sys", "class", "drm")
	devfs := path.Join(root, "dev", "dri")

	for _, devfsdir := range tc.devfsdirs {
		if err := os.MkdirAll(path.Join(devfs, devfsdir), 0750); err != nil {
			return "", "", fmt.Errorf("failed to create fake device directory: %w", err)
		}
	}

	if err := os.MkdirAll(sysfs, 0750); err != nil {
		return "", "", fmt.Errorf("failed to create fake base sysfs directory: %w", err)
	}

	if len(tc.pciAddresses) > 0 {
		if err := os.MkdirAll(filepath.Join(sysfs, ".devices"), 0750); err != nil {
			return "", "", fmt.Errorf("failed to create fake PCI address base: %w", err)
		}

		for pci, card := range tc.pciAddresses {
			fullPci := filepath.Join(sysfs, ".devices", pci)
			cardPath := filepath.Join(sysfs, card)

			if err := os.MkdirAll(fullPci, 0750); err != nil {
				return "", "", fmt.Errorf("failed to create fake PCI address entry: %w", err)
			}

			if err := os.MkdirAll(cardPath, 0750); err != nil {
				return "", "", fmt.Errorf("failed to create fake card entry: %w", err)
			}

			if err := os.Symlink(fullPci, filepath.Join(sysfs, card, "device")); err != nil {
				return "", "", fmt.Errorf("failed to create fake PCI address symlinks: %w", err)
			}
		}
	}

	for _, sysfsdir := range tc.sysfsdirs {
		if err := os.MkdirAll(path.Join(sysfs, sysfsdir), 0750); err != nil {
			return "", "", fmt.Errorf("failed to create fake device directory: %w", err)
		}
	}

	for filename, body := range tc.sysfsfiles {
		if err := os.WriteFile(path.Join(sysfs, filename), body, 0600); err != nil {
			return "", "", fmt.Errorf("failed to create fake vendor file: %w", err)
		}
	}

	for source, target := range tc.symlinkfiles {
		driverPath := path.Join(sysfs, target)
		symlinkPath := path.Join(sysfs, source)

		if err := os.MkdirAll(driverPath, 0750); err != nil {
			return "", "", fmt.Errorf("failed to create fake driver file: %w", err)
		}

		if err := os.Symlink(driverPath, symlinkPath); err != nil {
			return "", "", fmt.Errorf("failed to create fake driver symlink file: %w", err)
		}
	}

	// Return paths to sysfs and devfs roots
	return path.Join(root, "sys"), path.Join(root, "dev"), nil
}

func TestNewDevicePlugin(t *testing.T) {
	if newDevicePlugin("", "", cliOptions{sharedDevNum: 2}) == nil {
		t.Error("Failed to create plugin")
	}
}

func TestAllocate(t *testing.T) {
	plugin := newDevicePlugin("", "", cliOptions{sharedDevNum: 2})

	_, err := plugin.Allocate(&v1beta1.AllocateRequest{})
	if _, ok := err.(*dpapi.UseDefaultMethodError); !ok {
		t.Errorf("Unexpected return value: %+v", err)
	}
}

func TestScan(t *testing.T) {
	tcases := []TestCaseDetails{
		{
			name: "no sysfs mounted",
		},
		{
			name:      "no device installed",
			sysfsdirs: []string{"card0"},
		},
		{
			name:      "missing dev node",
			sysfsdirs: []string{"card0/device"},
			sysfsfiles: map[string][]byte{
				"card0/device/vendor": []byte("0x8086"),
			},
		},
		{
			name:      "one device",
			sysfsdirs: []string{"card0/device/drm/card0", "card0/device/drm/controlD64"},
			sysfsfiles: map[string][]byte{
				"card0/device/vendor": []byte("0x8086"),
			},
			symlinkfiles: map[string]string{
				"card0/device/driver": "drivers/i915",
			},
			devfsdirs: []string{
				"card0",
				"by-path/pci-0000:00:00.0-card",
				"by-path/pci-0000:00:00.0-render",
			},
			expectedI915Devs: 1,
		},
		{
			name:      "one device with xe driver",
			sysfsdirs: []string{"card0/device/drm/card0", "card0/device/drm/controlD64"},
			sysfsfiles: map[string][]byte{
				"card0/device/vendor": []byte("0x8086"),
			},
			symlinkfiles: map[string]string{
				"card0/device/driver": "drivers/xe",
			},
			devfsdirs: []string{
				"card0",
				"by-path/pci-0000:00:00.0-card",
				"by-path/pci-0000:00:00.0-render",
			},
			expectedXeDevs: 1,
		},
		{
			name:      "two devices with xe driver and monitoring",
			sysfsdirs: []string{"card0/device/drm/card0", "card0/device/drm/controlD64", "card1/device/drm/card1"},
			sysfsfiles: map[string][]byte{
				"card0/device/vendor": []byte("0x8086"),
				"card1/device/vendor": []byte("0x8086"),
			},
			symlinkfiles: map[string]string{
				"card0/device/driver": "drivers/xe",
				"card1/device/driver": "drivers/xe",
			},
			devfsdirs: []string{
				"card0",
				"by-path/pci-0000:00:00.0-card",
				"by-path/pci-0000:00:00.0-render",
				"card1",
				"by-path/pci-0000:00:01.0-card",
				"by-path/pci-0000:00:01.0-render",
			},
			options:            cliOptions{enableMonitoring: true},
			expectedXeDevs:     2,
			expectedXeMonitors: 1,
		},
		{
			name:      "two devices with xe and i915 drivers",
			sysfsdirs: []string{"card0/device/drm/card0", "card0/device/drm/controlD64", "card1/device/drm/card1"},
			sysfsfiles: map[string][]byte{
				"card0/device/vendor": []byte("0x8086"),
				"card1/device/vendor": []byte("0x8086"),
			},
			symlinkfiles: map[string]string{
				"card0/device/driver": "drivers/xe",
				"card1/device/driver": "drivers/i915",
			},
			devfsdirs: []string{
				"card0",
				"by-path/pci-0000:00:00.0-card",
				"by-path/pci-0000:00:00.0-render",
				"card1",
				"by-path/pci-0000:00:01.0-card",
				"by-path/pci-0000:00:01.0-render",
			},
			options:              cliOptions{enableMonitoring: true},
			expectedXeDevs:       1,
			expectedXeMonitors:   1,
			expectedI915Devs:     1,
			expectedI915Monitors: 1,
		},
		{
			name:      "two devices with only one allowed",
			sysfsdirs: []string{"card0/device/drm/card0", "card0/device/drm/controlD64", "card1/device/drm/card1"},
			sysfsfiles: map[string][]byte{
				"card0/device/vendor": []byte("0x8086"),
				"card0/device/device": []byte("0x1234"),
				"card1/device/vendor": []byte("0x8086"),
				"card1/device/device": []byte("0x9876"),
			},
			symlinkfiles: map[string]string{
				"card0/device/driver": "drivers/xe",
				"card1/device/driver": "drivers/i915",
			},
			devfsdirs: []string{
				"card0",
				"by-path/pci-0000:00:00.0-card",
				"by-path/pci-0000:00:00.0-render",
				"card1",
				"by-path/pci-0000:00:01.0-card",
				"by-path/pci-0000:00:01.0-render",
			},
			options:              cliOptions{enableMonitoring: true, allowIDs: "0x1234"},
			expectedXeDevs:       1,
			expectedXeMonitors:   1,
			expectedI915Devs:     0,
			expectedI915Monitors: 0,
		},
		{
			name:      "three devices with two allowed",
			sysfsdirs: []string{"card0/device/drm/card0", "card0/device/drm/controlD64", "card1/device/drm/card1", "card2/device/drm/card2"},
			sysfsfiles: map[string][]byte{
				"card0/device/vendor": []byte("0x8086"),
				"card0/device/device": []byte("0x1234"),
				"card1/device/vendor": []byte("0x8086"),
				"card1/device/device": []byte("0x9876"),
				"card2/device/vendor": []byte("0x8086"),
				"card2/device/device": []byte("0x0101"),
			},
			symlinkfiles: map[string]string{
				"card0/device/driver": "drivers/xe",
				"card1/device/driver": "drivers/i915",
				"card2/device/driver": "drivers/i915",
			},
			devfsdirs: []string{
				"card0",
				"by-path/pci-0000:00:00.0-card",
				"by-path/pci-0000:00:00.0-render",
				"card1",
				"by-path/pci-0000:00:01.0-card",
				"by-path/pci-0000:00:01.0-render",
				"card2",
				"by-path/pci-0000:00:02.0-card",
				"by-path/pci-0000:00:02.0-render",
			},
			options:              cliOptions{enableMonitoring: true, allowIDs: "0x1234,0x9876"},
			expectedXeDevs:       1,
			expectedXeMonitors:   1,
			expectedI915Devs:     1,
			expectedI915Monitors: 1,
		},
		{
			name:      "two devices with one denied",
			sysfsdirs: []string{"card0/device/drm/card0", "card0/device/drm/controlD64", "card1/device/drm/card1"},
			sysfsfiles: map[string][]byte{
				"card0/device/vendor": []byte("0x8086"),
				"card0/device/device": []byte("0x1234"),
				"card1/device/vendor": []byte("0x8086"),
				"card1/device/device": []byte("0x9876"),
			},
			symlinkfiles: map[string]string{
				"card0/device/driver": "drivers/xe",
				"card1/device/driver": "drivers/i915",
			},
			devfsdirs: []string{
				"card0",
				"by-path/pci-0000:00:00.0-card",
				"by-path/pci-0000:00:00.0-render",
				"card1",
				"by-path/pci-0000:00:01.0-card",
				"by-path/pci-0000:00:01.0-render",
			},
			options:              cliOptions{enableMonitoring: true, denyIDs: "0x1234"},
			expectedXeDevs:       0,
			expectedXeMonitors:   0,
			expectedI915Devs:     1,
			expectedI915Monitors: 1,
		},
		{
			name:      "sriov-1-pf-no-vfs + monitoring",
			sysfsdirs: []string{"card0/device/drm/card0", "card0/device/drm/controlD64"},
			sysfsfiles: map[string][]byte{
				"card0/device/vendor":       []byte("0x8086"),
				"card0/device/sriov_numvfs": []byte("0"),
			},
			symlinkfiles: map[string]string{
				"card0/device/driver": "drivers/i915",
			},
			devfsdirs:            []string{"card0"},
			options:              cliOptions{enableMonitoring: true},
			expectedI915Devs:     1,
			expectedI915Monitors: 1,
		},
		{
			name: "two sysfs records but one dev node",
			sysfsdirs: []string{
				"card0/device/drm/card0",
				"card1/device/drm/card1",
			},
			sysfsfiles: map[string][]byte{
				"card0/device/vendor": []byte("0x8086"),
				"card1/device/vendor": []byte("0x8086"),
			},
			symlinkfiles: map[string]string{
				"card0/device/driver": "drivers/i915",
				"card1/device/driver": "drivers/i915",
			},
			devfsdirs:        []string{"card0"},
			expectedI915Devs: 1,
		},
		{
			name: "sriov-1-pf-and-2-vfs",
			sysfsdirs: []string{
				"card0/device/drm/card0",
				"card1/device/drm/card1",
				"card2/device/drm/card2",
			},
			sysfsfiles: map[string][]byte{
				"card0/device/vendor":       []byte("0x8086"),
				"card0/device/sriov_numvfs": []byte("2"),
				"card1/device/vendor":       []byte("0x8086"),
				"card2/device/vendor":       []byte("0x8086"),
			},
			symlinkfiles: map[string]string{
				"card0/device/driver": "drivers/i915",
				"card1/device/driver": "drivers/i915",
				"card2/device/driver": "drivers/i915",
			},
			devfsdirs:        []string{"card0", "card1", "card2"},
			expectedI915Devs: 2,
		},
		{
			name: "two devices with 13 shares + monitoring",
			sysfsdirs: []string{
				"card0/device/drm/card0",
				"card1/device/drm/card1",
			},
			sysfsfiles: map[string][]byte{
				"card0/device/vendor": []byte("0x8086"),
				"card1/device/vendor": []byte("0x8086"),
			},
			symlinkfiles: map[string]string{
				"card0/device/driver": "drivers/i915",
				"card1/device/driver": "drivers/i915",
			},
			devfsdirs:            []string{"card0", "card1"},
			options:              cliOptions{sharedDevNum: 13, enableMonitoring: true},
			expectedI915Devs:     26,
			expectedI915Monitors: 1,
		},
		{
			name:      "wrong vendor",
			sysfsdirs: []string{"card0/device/drm/card0"},
			sysfsfiles: map[string][]byte{
				"card0/device/vendor": []byte("0xbeef"),
			},
			devfsdirs: []string{"card0"},
		},
		{
			name:      "wrong vendor with 13 shares + monitoring",
			sysfsdirs: []string{"card0/device/drm/card0"},
			sysfsfiles: map[string][]byte{
				"card0/device/vendor": []byte("0xbeef"),
			},
			devfsdirs: []string{"card0"},
			options:   cliOptions{sharedDevNum: 13, enableMonitoring: true},
		},
		{
			name:      "two devices with xe and i915 drivers + single monitoring",
			sysfsdirs: []string{"card0/device/drm/card0", "card0/device/drm/controlD64", "card1/device/drm/card1"},
			sysfsfiles: map[string][]byte{
				"card0/device/vendor": []byte("0x8086"),
				"card1/device/vendor": []byte("0x8086"),
			},
			symlinkfiles: map[string]string{
				"card0/device/driver": "drivers/xe",
				"card1/device/driver": "drivers/i915",
			},
			devfsdirs: []string{
				"card0",
				"by-path/pci-0000:00:00.0-card",
				"by-path/pci-0000:00:00.0-render",
				"card1",
				"by-path/pci-0000:00:01.0-card",
				"by-path/pci-0000:00:01.0-render",
			},
			options:             cliOptions{enableMonitoring: true, monitoringMode: monitoringModeSingle},
			expectedXeDevs:      1,
			expectedI915Devs:    1,
			expectedGpuMonitors: 1,
		},
		{
			name:      "two devices with xe driver + single monitoring",
			sysfsdirs: []string{"card0/device/drm/card0", "card0/device/drm/controlD64", "card1/device/drm/card1"},
			sysfsfiles: map[string][]byte{
				"card0/device/vendor": []byte("0x8086"),
				"card1/device/vendor": []byte("0x8086"),
			},
			symlinkfiles: map[string]string{
				"card0/device/driver": "drivers/xe",
				"card1/device/driver": "drivers/xe",
			},
			devfsdirs: []string{
				"card0",
				"by-path/pci-0000:00:00.0-card",
				"by-path/pci-0000:00:00.0-render",
				"card1",
				"by-path/pci-0000:00:01.0-card",
				"by-path/pci-0000:00:01.0-render",
			},
			options:             cliOptions{enableMonitoring: true, monitoringMode: monitoringModeSingle},
			expectedXeDevs:      2,
			expectedGpuMonitors: 1,
		},
		{
			name:      "no sysfs records",
			sysfsdirs: []string{"non_gpu_card"},
		},
	}

	for _, tc := range tcases {
		if tc.options.sharedDevNum == 0 {
			tc.options.sharedDevNum = 1
		}

		t.Run(tc.name, func(t *testing.T) {
			root, err := os.MkdirTemp("", "test_new_device_plugin")
			if err != nil {
				t.Fatalf("Can't create temporary directory: %+v", err)
			}
			// dirs/files need to be removed for the next test
			defer os.RemoveAll(root)

			sysfs, devfs, err := createTestFiles(root, tc)
			if err != nil {
				t.Errorf("Unexpected error: %+v", err)
			}

			plugin := newDevicePlugin(sysfs, devfs, tc.options)

			notifier := &mockNotifier{
				scanDone: plugin.scanDone,
			}

			err = plugin.Scan(notifier)
			// Scans in GPU plugin never fail
			if err != nil {
				t.Errorf("Unexpected error: %+v", err)
			}
			if tc.expectedI915Devs != notifier.i915Count {
				t.Errorf("Expected %d, discovered %d devices (i915)",
					tc.expectedI915Devs, notifier.i915Count)
			}
			if tc.expectedI915Monitors != notifier.i915monitorCount {
				t.Errorf("Expected %d, discovered %d monitors (i915)",
					tc.expectedI915Monitors, notifier.i915monitorCount)
			}
			if tc.expectedXeDevs != notifier.xeCount {
				t.Errorf("Expected %d, discovered %d devices (XE)",
					tc.expectedXeDevs, notifier.xeCount)
			}
			if tc.expectedXeMonitors != notifier.xeMonitorCount {
				t.Errorf("Expected %d, discovered %d monitors (XE)",
					tc.expectedXeMonitors, notifier.xeMonitorCount)
			}
			if tc.expectedGpuMonitors != notifier.gpuMonitorCount {
				t.Errorf("Expected %d, discovered %d monitors (gpu/combined)",
					tc.expectedGpuMonitors, notifier.gpuMonitorCount)
			}
		})
	}
}

// TestScanSriovPfInMonitoring verifies that a PF with VFs is not allocatable
// but its device nodes are still included in the monitoring resource.
func TestScanSriovPfInMonitoring(t *testing.T) {
	tc := TestCaseDetails{
		sysfsdirs: []string{
			"card0/device/drm/card0",
			"card1/device/drm/card1",
		},
		sysfsfiles: map[string][]byte{
			"card0/device/vendor":       []byte("0x8086"),
			"card0/device/sriov_numvfs": []byte("1"),
			"card1/device/vendor":       []byte("0x8086"),
		},
		symlinkfiles: map[string]string{
			"card0/device/driver": "drivers/xe",
			"card1/device/driver": "drivers/xe",
		},
		devfsdirs: []string{"card0", "card1"},
	}

	for _, mode := range []string{monitoringModeSingle, monitoringModeSplit} {
		t.Run(mode, func(t *testing.T) {
			sysfs, devfs, err := createTestFiles(t.TempDir(), tc)
			if err != nil {
				t.Fatalf("Unexpected error: %+v", err)
			}

			plugin := newDevicePlugin(sysfs, devfs, cliOptions{
				sharedDevNum:     1,
				enableMonitoring: true,
				monitoringMode:   mode,
			})

			tree, err := plugin.scan()
			if err != nil {
				t.Fatalf("Unexpected error: %+v", err)
			}

			if _, ok := tree[deviceTypeXe]["card1-0"]; !ok || len(tree[deviceTypeXe]) != 1 {
				t.Errorf("Expected only VF card1 to be allocatable, got %v", tree[deviceTypeXe])
			}

			res := monitorResourceCombined
			if mode == monitoringModeSplit {
				res = deviceTypeXe + monitorSuffix
			}

			expected := dpapi.NewDeviceInfoWithTopologyHints(v1beta1.Healthy, []v1beta1.DeviceSpec{
				{HostPath: path.Join(devfs, "dri", "card0"), ContainerPath: path.Join(devfs, "dri", "card0"), Permissions: "rw"},
				{HostPath: path.Join(devfs, "dri", "card1"), ContainerPath: path.Join(devfs, "dri", "card1"), Permissions: "rw"},
			}, nil, nil, nil, nil, nil)

			if !expected.Equal(tree[res][monitorID]) {
				t.Errorf("Monitoring resource %s doesn't contain both PF and VF nodes: %+v", res, tree[res])
			}
		})
	}
}

// TestScanDriverUnbindRebind mimics unbinding GPUs from their driver and
// binding them back, possibly to another driver, while the plugin keeps
// scanning. A card without a driver must not be advertised under any resource,
// and a card must not inherit the driver of the card scanned before it.
func TestScanDriverUnbindRebind(t *testing.T) {
	cards := []string{"card0", "card1", "card2"}

	tc := TestCaseDetails{
		sysfsfiles:   map[string][]byte{},
		symlinkfiles: map[string]string{},
	}

	for i, card := range cards {
		tc.sysfsdirs = append(tc.sysfsdirs, card+"/device/drm/"+card, fmt.Sprintf("%s/device/drm/controlD%d", card, 64+i))
		tc.sysfsfiles[card+"/device/vendor"] = []byte("0x8086")
		tc.symlinkfiles[card+"/device/driver"] = "drivers/xe"
		tc.devfsdirs = append(tc.devfsdirs, card)
	}

	root := t.TempDir()

	sysfs, devfs, err := createTestFiles(root, tc)
	if err != nil {
		t.Fatalf("Unexpected error: %+v", err)
	}

	drmDir := path.Join(sysfs, "class", "drm")
	for _, driver := range []string{deviceTypeXe, deviceTypeI915} {
		if err := os.MkdirAll(path.Join(drmDir, "drivers", driver), 0750); err != nil {
			t.Fatalf("failed to create fake driver dir: %+v", err)
		}
	}

	unbind := func(cards ...string) func() error {
		return func() error {
			for _, card := range cards {
				if err := os.Remove(path.Join(drmDir, card, "device", "driver")); err != nil {
					return err
				}
			}

			return nil
		}
	}

	bind := func(driver string, cards ...string) func() error {
		return func() error {
			for _, card := range cards {
				if err := os.Symlink(path.Join(drmDir, "drivers", driver), path.Join(drmDir, card, "device", "driver")); err != nil {
					return err
				}
			}

			return nil
		}
	}

	const sharedDevNum = 5

	plugin := newDevicePlugin(sysfs, devfs, cliOptions{
		sharedDevNum:     sharedDevNum,
		enableMonitoring: true,
		monitoringMode:   monitoringModeSplit,
	})

	xeMonitor := deviceTypeXe + monitorSuffix
	i915Monitor := deviceTypeI915 + monitorSuffix

	steps := []struct {
		change   func() error
		expected map[string]int
		name     string
	}{
		{
			name:     "all bound to xe",
			change:   func() error { return nil },
			expected: map[string]int{deviceTypeXe: 3 * sharedDevNum, xeMonitor: 1},
		},
		{
			name:     "middle card unbound",
			change:   unbind("card1"),
			expected: map[string]int{deviceTypeXe: 2 * sharedDevNum, xeMonitor: 1},
		},
		{
			name:   "middle card bound to i915",
			change: bind(deviceTypeI915, "card1"),
			expected: map[string]int{
				deviceTypeXe: 2 * sharedDevNum, xeMonitor: 1,
				deviceTypeI915: sharedDevNum, i915Monitor: 1,
			},
		},
		{
			name:     "middle card unbound from i915",
			change:   unbind("card1"),
			expected: map[string]int{deviceTypeXe: 2 * sharedDevNum, xeMonitor: 1},
		},
		{
			name:     "middle card bound back to xe",
			change:   bind(deviceTypeXe, "card1"),
			expected: map[string]int{deviceTypeXe: 3 * sharedDevNum, xeMonitor: 1},
		},
		{
			name:     "all unbound",
			change:   unbind(cards...),
			expected: map[string]int{},
		},
		{
			name:     "all bound to i915",
			change:   bind(deviceTypeI915, cards...),
			expected: map[string]int{deviceTypeI915: 3 * sharedDevNum, i915Monitor: 1},
		},
		{
			name:     "all unbound from i915",
			change:   unbind(cards...),
			expected: map[string]int{},
		},
		{
			name:     "all bound back to xe",
			change:   bind(deviceTypeXe, cards...),
			expected: map[string]int{deviceTypeXe: 3 * sharedDevNum, xeMonitor: 1},
		},
	}

	for _, step := range steps {
		if err := step.change(); err != nil {
			t.Fatalf("%s: failed to modify sysfs: %+v", step.name, err)
		}

		tree, err := plugin.scan()
		if err != nil {
			t.Fatalf("%s: unexpected scan error: %+v", step.name, err)
		}

		for res, expected := range step.expected {
			if count := tree.DeviceTypeCount(res); count != expected {
				t.Errorf("%s: expected %d %s devices, got %d", step.name, expected, res, count)
			}
		}

		// Catches also devices advertised under unexpected resources, e.g. an empty driver name.
		for res := range tree {
			if _, ok := step.expected[res]; !ok {
				t.Errorf("%s: unexpected resource %q with %d devices", step.name, res, tree.DeviceTypeCount(res))
			}
		}
	}
}

func TestScanWithHealth(t *testing.T) {
	tcases := []TestCaseDetails{
		{
			name:      "one device with no symlink",
			sysfsdirs: []string{"card0/device/drm/card0", "card0/device/drm/controlD64"},
			sysfsfiles: map[string][]byte{
				"card0/device/vendor": []byte("0x8086"),
			},
			symlinkfiles: map[string]string{
				"card0/device/driver": "drivers/i915",
			},
			devfsdirs: []string{
				"card0",
				"by-path/pci-0000:00:00.0-card",
				"by-path/pci-0000:00:00.0-render",
			},
			expectedI915Devs: 1,
		},
		{
			name:         "one device with proper symlink",
			pciAddresses: map[string]string{"0000:00:00.0": "card0"},
			sysfsdirs:    []string{"card0/device/drm/card0", "card0/device/drm/controlD64"},
			sysfsfiles: map[string][]byte{
				"card0/device/vendor": []byte("0x8086"),
			},
			symlinkfiles: map[string]string{
				"card0/device/driver": "drivers/i915",
			},
			devfsdirs: []string{
				"card0",
				"by-path/pci-0000:00:00.0-card",
				"by-path/pci-0000:00:00.0-render",
			},
			expectedI915Devs: 1,
			l0mock: &mockL0Service{
				healthy: true,
			},
		},
		{
			name:         "one device with failure on temp reading",
			pciAddresses: map[string]string{"0000:00:00.0": "card0"},
			sysfsdirs:    []string{"card0/device/drm/card0", "card0/device/drm/controlD64"},
			sysfsfiles: map[string][]byte{
				"card0/device/vendor": []byte("0x8086"),
			},
			symlinkfiles: map[string]string{
				"card0/device/driver": "drivers/i915",
			},
			devfsdirs: []string{
				"card0",
				"by-path/pci-0000:00:00.0-card",
				"by-path/pci-0000:00:00.0-render",
			},
			expectedI915Devs: 1,
			l0mock: &mockL0Service{
				healthy:  true,
				failTemp: true,
			},
		},
		{
			name:         "one unhealthy device with proper symlink",
			pciAddresses: map[string]string{"0000:00:00.0": "card0"},
			sysfsdirs:    []string{"card0/device/drm/card0", "card0/device/drm/controlD64"},
			sysfsfiles: map[string][]byte{
				"card0/device/vendor": []byte("0x8086"),
			},
			symlinkfiles: map[string]string{
				"card0/device/driver": "drivers/i915",
			},
			devfsdirs: []string{
				"card0",
				"by-path/pci-0000:00:00.0-card",
				"by-path/pci-0000:00:00.0-render",
			},
			expectedI915Devs: 1,
			l0mock: &mockL0Service{
				healthy: false,
			},
		},
		{
			name:         "one device with proper symlink returns error",
			pciAddresses: map[string]string{"0000:00:00.0": "card0"},
			sysfsdirs:    []string{"card0/device/drm/card0", "card0/device/drm/controlD64"},
			sysfsfiles: map[string][]byte{
				"card0/device/vendor": []byte("0x8086"),
			},
			symlinkfiles: map[string]string{
				"card0/device/driver": "drivers/i915",
			},
			devfsdirs: []string{
				"card0",
				"by-path/pci-0000:00:00.0-card",
				"by-path/pci-0000:00:00.0-render",
			},
			expectedI915Devs: 1,
			l0mock: &mockL0Service{
				fail: true,
			},
		},
	}

	for _, tc := range tcases {
		if tc.options.sharedDevNum == 0 {
			tc.options.sharedDevNum = 1
		}

		t.Run(tc.name, func(t *testing.T) {
			root, err := os.MkdirTemp("", "test_new_device_plugin")
			if err != nil {
				t.Fatalf("can't create temporary directory: %+v", err)
			}

			// dirs/files need to be removed for the next test
			defer os.RemoveAll(root)

			sysfs, devfs, err := createTestFiles(root, tc)
			if err != nil {
				t.Errorf("unexpected error: %+v", err)
			}

			plugin := newDevicePlugin(sysfs, devfs, tc.options)

			plugin.levelzeroService = tc.l0mock

			notifier := &mockNotifier{
				scanDone: plugin.scanDone,
			}

			err = plugin.Scan(notifier)
			// Scans in GPU plugin never fail
			if err != nil {
				t.Errorf("unexpected error: %+v", err)
			}
			if tc.expectedI915Devs != notifier.i915Count {
				t.Errorf("Expected %d, discovered %d devices (i915)",
					tc.expectedI915Devs, notifier.i915Count)
			}
			if tc.expectedI915Monitors != notifier.i915monitorCount {
				t.Errorf("Expected %d, discovered %d monitors (i915)",
					tc.expectedI915Monitors, notifier.i915monitorCount)
			}
		})
	}
}

func TestScanWsl(t *testing.T) {
	tcases := []TestCaseDetails{
		{
			name:            "one wsl device",
			expectedDxgDevs: 1,
			l0mock: &mockL0Service{
				indices: []uint32{0},
			},
		},
		{
			name:            "four wsl device",
			expectedDxgDevs: 4,
			l0mock: &mockL0Service{
				indices: []uint32{0, 1, 2, 3},
			},
		},
	}

	for _, tc := range tcases {
		if tc.options.sharedDevNum == 0 {
			tc.options.sharedDevNum = 1
		}

		t.Run(tc.name, func(t *testing.T) {
			root, err := os.MkdirTemp("", "test_new_device_plugin")
			if err != nil {
				t.Fatalf("can't create temporary directory: %+v", err)
			}

			// dirs/files need to be removed for the next test
			defer os.RemoveAll(root)

			sysfs, devfs, err := createTestFiles(root, tc)
			if err != nil {
				t.Errorf("unexpected error: %+v", err)
			}

			plugin := newDevicePlugin(sysfs, devfs, tc.options)
			plugin.options.wslScan = true
			plugin.levelzeroService = tc.l0mock

			notifier := &mockNotifier{
				scanDone: plugin.scanDone,
			}

			err = plugin.Scan(notifier)
			// Scans in GPU plugin never fail
			if err != nil {
				t.Errorf("unexpected error: %+v", err)
			}
			if tc.expectedDxgDevs != notifier.dxgCount {
				t.Errorf("Expected %d, discovered %d devices (dxg)",
					tc.expectedI915Devs, notifier.i915Count)
			}
		})
	}
}

// Would be nice to combine these with the overall Scan unit tests.
func createBypathTestFiles(t *testing.T, card, root, linkFile string, bypathFiles []string) (string, string) {
	drmPath := path.Join(root, "sys/class/drm/", card)
	devPath := path.Join(root, "sys", linkFile)
	byPath := path.Join(root, "by-path")

	if linkFile != "" {
		if err := os.MkdirAll(filepath.Dir(devPath), 0700); err != nil {
			t.Fatal("Couldn't create test dev dir", err)
		}

		if err := os.MkdirAll(filepath.Dir(drmPath), 0700); err != nil {
			t.Fatal("Couldn't create test drm dir", err)
		}

		if err := os.WriteFile(devPath, []byte{0}, 0o600); err != nil {
			t.Fatal("Couldn't create card file", err)
		}

		if err := os.Symlink(devPath, drmPath); err != nil {
			t.Fatal("Couldn't create symlink between PCI path and sysfs drm path")
		}
	}

	if len(bypathFiles) > 0 {
		if err := os.MkdirAll(byPath, 0700); err != nil {
			t.Fatal("Mkdir failed:", byPath)
		}

		for _, f := range bypathFiles {
			if err := os.WriteFile(path.Join(byPath, f), []byte{1}, 0o600); err != nil {
				t.Fatal("WriteFile failed:", path.Join(byPath, f))
			}
		}
	}

	return drmPath, byPath
}

func TestBypath(t *testing.T) {
	type testData struct {
		desc        string
		linkpath    string
		bypathFiles []string
		pciAddrOk   bool
		mountCount  int
	}

	const cardName string = "card0"

	tds := []testData{
		{
			"card with two by-path files",
			"00.10.2/00.334.302/0.0.1.00/0000:0f:05.0/drm/" + cardName,
			[]string{"pci-0000:0f:05.0-card", "pci-0000:0f:05.0-render"},
			true,
			2,
		},
		{
			"different by-path files",
			"00.10.2/00.334.302/0.0.1.00/0000:ff:05.0/drm/" + cardName,
			[]string{"pci-0000:0f:05.0-card", "pci-0000:0f:05.0-render"},
			true,
			0,
		},
		{
			"invalid PCI address",
			"00.10.2/00.334.302/0.0.1.00/000:ff:05.1/drm/" + cardName,
			[]string{"pci-0000:0f:05.0-card", "pci-0000:0f:05.0-render"},
			false,
			0,
		},
		{
			"symlink without card",
			"00.10.2/00.334.302/0.0.1.00/0000:0f:05.0/drm",
			[]string{"pci-0000:0f:05.0-card", "pci-0000:0f:05.0-render"},
			false,
			0,
		},
		{
			"no symlink",
			"",
			[]string{"pci-0000:0f:05.0-card", "pci-0000:0f:05.0-render"},
			false,
			0,
		},
		{
			"card with extra by-path files",
			"00.10.2/00.334.302/0.0.1.00/0000:0f:05.0/drm/" + cardName,
			[]string{"pci-0000:0f:05.0-card", "pci-0000:0f:05.0-render", "pci-0000:0f:05.0-platform-simple-framebuffer.0-card"},
			true,
			2,
		},
		{
			"no by-path files",
			"00.10.2/00.334.302/0.0.1.00/0000:0f:05.0/drm/" + cardName,
			[]string{},
			true,
			0,
		},
	}

	for _, td := range tds {
		root, err := os.MkdirTemp("", "test_bypath_mounting")
		if err != nil {
			t.Fatalf("Can't create temporary directory: %+v", err)
		}
		// dirs/files need to be removed for the next test
		defer os.RemoveAll(root)

		plugin := newDevicePlugin("/", "/", cliOptions{})

		drmPath, byPath := createBypathTestFiles(t, cardName, root, td.linkpath, td.bypathFiles)

		pciAddr, pciErr := plugin.pciAddressForCard(drmPath, cardName)

		if pciErr != nil && td.pciAddrOk {
			t.Errorf("%s: failed to retrieve pci address when it should have", td.desc)
		}

		if pciErr != nil {
			continue
		}

		mounts := plugin.bypathMountsForPci(pciAddr, byPath)

		if len(mounts) != td.mountCount {
			t.Errorf("%s: Wrong number of mounts %d vs. %d", td.desc, len(mounts), td.mountCount)
		}

		absPaths := []string{}
		for _, link := range td.bypathFiles {
			absPaths = append(absPaths, path.Join(byPath, link))
		}

		for idx := range mounts {
			if !slices.Contains(absPaths, mounts[idx].ContainerPath) {
				t.Errorf("%s: containerpath is incorrect: %s", td.desc, mounts[idx].ContainerPath)
			}

			if !slices.Contains(absPaths, mounts[idx].HostPath) {
				t.Errorf("%s: hostpath is incorrect: %s", td.desc, mounts[idx].HostPath)
			}
		}
	}
}

func TestPciDeviceForCard(t *testing.T) {
	root, err := os.MkdirTemp("", "test_pci_device_for_card")
	if err != nil {
		t.Fatalf("Can't create temporary directory: %+v", err)
	}
	// dirs/files need to be removed for the next test
	defer os.RemoveAll(root)

	sysfs := path.Join(root, "sys")

	cardPath := filepath.Join(sysfs, "class", "drm", "card0")
	cardDevicePath := filepath.Join(cardPath, "device")

	if err = os.MkdirAll(cardDevicePath, 0750); err != nil {
		t.Fatalf("Card device path creation failed: %+v", err)
	}

	data := "0x5959"

	err = os.WriteFile(filepath.Join(cardDevicePath, "device"), []byte(data), 0o600)
	if err != nil {
		t.Fatalf("Device id write failed: %+v", err)
	}

	id, err := pciDeviceIDForCard(cardPath)

	if err != nil {
		t.Errorf("Failed to get device id for card: %+v", err)
	}

	if id != data {
		t.Errorf("Wrong id received %s vs %s", id, data)
	}

	// Check bad device

	cardPath = filepath.Join(sysfs, "class", "drm", "card1")
	cardDevicePath = filepath.Join(cardPath, "device")

	if err = os.MkdirAll(cardDevicePath, 0750); err != nil {
		t.Fatalf("Card device path creation failed: %+v", err)
	}

	err = os.WriteFile(filepath.Join(cardDevicePath, "devicebad"), []byte(data), 0o600)
	if err != nil {
		t.Fatalf("Device id write failed: %+v", err)
	}

	id, err = pciDeviceIDForCard(cardPath)

	if err == nil {
		t.Errorf("ID received when it shouldn't be possible: %s", id)
	}
}

type symlinkItem struct {
	old string
	new string
}

func createSymlinks(t *testing.T, base string, links []symlinkItem) {
	for _, link := range links {
		linkOld := filepath.Join(base, link.old)
		linkNew := filepath.Join(base, link.new)

		if _, err := os.Stat(linkOld); err != nil {
			if err := os.MkdirAll(linkOld, 0o750); err != nil && !errors.Is(err, os.ErrExist) {
				t.Fatalf("Failed to create symlink base dir: %+v", err)
			}
		}

		d := filepath.Dir(linkNew)
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal("Failed to create symlink new dir", err)
		}

		if err := os.Symlink(linkOld, linkNew); err != nil {
			t.Fatal("Failed to create symlink from old to new", err)
		}
	}
}

func createFiles(t *testing.T, base string, files map[string][]byte) {
	for file, content := range files {
		fp := filepath.Join(base, file)
		dir := filepath.Dir(fp)

		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal("Failed to create dev directories", err)
		}

		if err := os.WriteFile(fp, content, 0o600); err != nil {
			t.Fatal("Failed to create dev file", err)
		}
	}
}

func createDirs(t *testing.T, base string, dirs []string) {
	for _, dir := range dirs {
		if err := os.MkdirAll(filepath.Join(base, dir), 0o750); err != nil {
			t.Fatal("Failed to create sysfs directories", err)
		}
	}
}

func TestCDIDeviceInclusion(t *testing.T) {
	root, err := os.MkdirTemp("", "test_cdidevice")
	if err != nil {
		t.Fatalf("Can't create temporary directory: %+v", err)
	}
	// dirs/files need to be removed for the next test
	defer os.RemoveAll(root)

	sysfs := path.Join(root, "sys")
	devfs := path.Join(root, "dev")

	sysfslinks := []symlinkItem{
		{"/0042:01:02.0", "/class/drm/card0"},
		{"/0042:01:05.0", "/class/drm/card1"},
		{"driver/i915", "/class/drm/card0/device/driver"},
		{"driver/xe", "/class/drm/card1/device/driver"},
	}

	devfslinks := []symlinkItem{
		{"/dri/card0", "/dri/by-path/pci-0042:01:02.0-card"},
		{"/dri/renderD128", "/dri/by-path/pci-0042:01:02.0-render"},
		{"/dri/card1", "/dri/by-path/pci-0042:01:05.0-card"},
		{"/dri/renderD129", "/dri/by-path/pci-0042:01:05.0-render"},
	}

	sysfsDirs := []string{
		"class/drm/card0/device/drm/card0",
		"class/drm/card0/device/drm/renderD128",
		"class/drm/card1/device/drm/card1",
		"class/drm/card1/device/drm/renderD129",
	}

	sysfsFiles := map[string][]byte{
		"class/drm/card0/device/device": []byte("0x9a49"),
		"class/drm/card0/device/vendor": []byte("0x8086"),
		"class/drm/card1/device/device": []byte("0x9a48"),
		"class/drm/card1/device/vendor": []byte("0x8086"),
	}

	devfsfiles := map[string][]byte{
		"/dri/card0":      []byte("1"),
		"/dri/renderD128": []byte("1"),
		"/dri/card1":      []byte("1"),
		"/dri/renderD129": []byte("1"),
	}

	createSymlinks(t, sysfs, sysfslinks)
	createFiles(t, devfs, devfsfiles)
	createFiles(t, sysfs, sysfsFiles)
	createDirs(t, sysfs, sysfsDirs)
	createSymlinks(t, devfs, devfslinks)

	plugin := newDevicePlugin(sysfs, devfs, cliOptions{sharedDevNum: 1})

	tree, err := plugin.scan()

	if err != nil {
		t.Error("Failed to get device id for card")
	}

	refTree := dpapi.NewDeviceTree()
	refTree.AddDevice("i915", "card0-0", dpapi.NewDeviceInfo("Healthy", []v1beta1.DeviceSpec{
		{ContainerPath: devfs + "/dri/card0", HostPath: devfs + "/dri/card0", Permissions: "rw"},
		{ContainerPath: devfs + "/dri/renderD128", HostPath: devfs + "/dri/renderD128", Permissions: "rw"},
	}, []v1beta1.Mount{
		{ContainerPath: devfs + "/dri/by-path/pci-0042:01:02.0-card", HostPath: devfs + "/dri/by-path/pci-0042:01:02.0-card", ReadOnly: true},
		{ContainerPath: devfs + "/dri/by-path/pci-0042:01:02.0-render", HostPath: devfs + "/dri/by-path/pci-0042:01:02.0-render", ReadOnly: true},
	}, nil, nil, &cdispec.Spec{
		Version: dpapi.CDIVersion,
		Kind:    dpapi.CDIVendor + "/gpu",
		Devices: []cdispec.Device{
			{
				Name: "card0",
				ContainerEdits: cdispec.ContainerEdits{
					DeviceNodes: []*cdispec.DeviceNode{
						{Path: devfs + "/dri/card0", HostPath: devfs + "/dri/card0", Permissions: "rw"},
						{Path: devfs + "/dri/renderD128", HostPath: devfs + "/dri/renderD128", Permissions: "rw"},
					},
					Mounts: []*cdispec.Mount{
						{
							HostPath:      devfs + "/dri/by-path/pci-0042:01:02.0-card",
							ContainerPath: devfs + "/dri/by-path/pci-0042:01:02.0-card",
							Options:       []string{"bind", "ro"},
							Type:          "none",
						},
						{
							HostPath:      devfs + "/dri/by-path/pci-0042:01:02.0-render",
							ContainerPath: devfs + "/dri/by-path/pci-0042:01:02.0-render",
							Options:       []string{"bind", "ro"},
							Type:          "none",
						},
					},
				},
			},
		},
	}))
	refTree.AddDevice("xe", "card1-0", dpapi.NewDeviceInfo("Healthy", []v1beta1.DeviceSpec{
		{ContainerPath: devfs + "/dri/card1", HostPath: devfs + "/dri/card1", Permissions: "rw"},
		{ContainerPath: devfs + "/dri/renderD129", HostPath: devfs + "/dri/renderD129", Permissions: "rw"},
	}, []v1beta1.Mount{
		{ContainerPath: devfs + "/dri/by-path/pci-0042:01:05.0-card", HostPath: devfs + "/dri/by-path/pci-0042:01:05.0-card", ReadOnly: true},
		{ContainerPath: devfs + "/dri/by-path/pci-0042:01:05.0-render", HostPath: devfs + "/dri/by-path/pci-0042:01:05.0-render", ReadOnly: true},
	}, nil, nil, &cdispec.Spec{
		Version: dpapi.CDIVersion,
		Kind:    dpapi.CDIVendor + "/gpu",
		Devices: []cdispec.Device{
			{
				Name: "card1",
				ContainerEdits: cdispec.ContainerEdits{
					DeviceNodes: []*cdispec.DeviceNode{
						{Path: devfs + "/dri/card1", HostPath: devfs + "/dri/card1", Permissions: "rw"},
						{Path: devfs + "/dri/renderD129", HostPath: devfs + "/dri/renderD129", Permissions: "rw"},
					},
					Mounts: []*cdispec.Mount{
						{
							HostPath:      devfs + "/dri/by-path/pci-0042:01:05.0-card",
							ContainerPath: devfs + "/dri/by-path/pci-0042:01:05.0-card",
							Options:       []string{"bind", "ro"},
							Type:          "none",
						},
						{
							HostPath:      devfs + "/dri/by-path/pci-0042:01:05.0-render",
							ContainerPath: devfs + "/dri/by-path/pci-0042:01:05.0-render",
							Options:       []string{"bind", "ro"},
							Type:          "none",
						},
					},
				},
			},
		},
	}))

	if !deviceTreesEqual(tree, refTree) {
		t.Error("Received device tree isn't expected\n", tree, "\n", refTree)
	}

	if tree.DeviceTypeCount("i915") != 1 {
		t.Error("Invalid count for device (i915)")
	}
	if tree.DeviceTypeCount("xe") != 1 {
		t.Error("Invalid count for device (xe)")
	}
}

func TestByPathOptions(t *testing.T) {
	root, err := os.MkdirTemp("", "test_bypathoptions")
	if err != nil {
		t.Fatalf("Can't create temporary directory: %+v", err)
	}
	// dirs/files need to be removed for the next test
	defer os.RemoveAll(root)

	sysfs := path.Join(root, "sys")
	devfs := path.Join(root, "dev")

	sysfslinks := []symlinkItem{
		{"/0042:01:02.0", "/class/drm/card0"},
		{"/0042:01:05.0", "/class/drm/card1"},
		{"driver/i915", "/class/drm/card0/device/driver"},
		{"driver/xe", "/class/drm/card1/device/driver"},
	}

	devfslinks := []symlinkItem{
		{"/dri/card0", "/dri/by-path/pci-0042:01:02.0-card"},
		{"/dri/renderD128", "/dri/by-path/pci-0042:01:02.0-render"},
		{"/dri/card1", "/dri/by-path/pci-0042:01:05.0-card"},
		{"/dri/renderD129", "/dri/by-path/pci-0042:01:05.0-render"},
	}

	sysfsDirs := []string{
		"class/drm/card0/device/drm/card0",
		"class/drm/card0/device/drm/renderD128",
		"class/drm/card1/device/drm/card1",
		"class/drm/card1/device/drm/renderD129",
	}

	sysfsFiles := map[string][]byte{
		"class/drm/card0/device/device": []byte("0x9a49"),
		"class/drm/card0/device/vendor": []byte("0x8086"),
		"class/drm/card1/device/device": []byte("0x9a48"),
		"class/drm/card1/device/vendor": []byte("0x8086"),
	}

	devfsfiles := map[string][]byte{
		"/dri/card0":      []byte("1"),
		"/dri/renderD128": []byte("1"),
		"/dri/card1":      []byte("1"),
		"/dri/renderD129": []byte("1"),
	}

	createSymlinks(t, sysfs, sysfslinks)
	createFiles(t, devfs, devfsfiles)
	createFiles(t, sysfs, sysfsFiles)
	createDirs(t, sysfs, sysfsDirs)
	createSymlinks(t, devfs, devfslinks)

	plugin := newDevicePlugin(sysfs, devfs, cliOptions{sharedDevNum: 1, bypathMount: bypathOptionAll})

	devSpecs := []v1beta1.DeviceSpec{}

	sysfsPath := filepath.Join(sysfs, "class", "drm", "card0")

	mounts, _ := plugin.createMountsAndCDIDevices(sysfsPath, "card0", devSpecs)

	if len(mounts) != 1 {
		t.Error("Invalid count for mounts for by-path option 'all'")
	}
	if !strings.HasSuffix(mounts[0].ContainerPath, "/by-path") {
		t.Error("Invalid container path mount for by-path option 'all'")
	}

	plugin.options.bypathMount = bypathOptionNone

	mounts, _ = plugin.createMountsAndCDIDevices(sysfsPath, "card0", devSpecs)

	if len(mounts) != 0 {
		t.Error("Invalid count for mounts for by-path option 'none'")
	}

	plugin.options.bypathMount = bypathOptionSingle

	mounts, _ = plugin.createMountsAndCDIDevices(sysfsPath, "card0", devSpecs)

	if len(mounts) != 2 {
		t.Error("Invalid count for mounts for by-path option 'single'")
	}
	if !strings.HasSuffix(mounts[0].ContainerPath, "by-path/pci-0042:01:02.0-card") {
		t.Error("Invalid container path mount for by-path option 'single'")
	}
	if !strings.HasSuffix(mounts[1].ContainerPath, "by-path/pci-0042:01:02.0-render") {
		t.Error("Invalid container path mount for by-path option 'single'")
	}
}

func TestParsePCIDeviceIDs(t *testing.T) {
	tests := []struct {
		name      string
		input     string
		wantError bool
	}{
		{
			name:      "valid single ID",
			input:     "0x1234",
			wantError: false,
		},
		{
			name:      "valid multiple IDs",
			input:     "0x1234,0x5678,0x9abc",
			wantError: false,
		},
		{
			name:      "valid IDs with spaces",
			input:     " 0x1234 , 0x5678 ",
			wantError: false,
		},
		{
			name:      "empty string",
			input:     "",
			wantError: false,
		},
		{
			name:      "invalid ID format",
			input:     "0x1234,abcd",
			wantError: true,
		},
		{
			name:      "invalid hex length",
			input:     "0x123,0x5678",
			wantError: true,
		},
		{
			name:      "extra comma",
			input:     "0x1234,",
			wantError: true,
		},
		{
			name:      "capita hex",
			input:     "0xAA12,",
			wantError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validatePCIDeviceIDs(tt.input)
			if (err != nil) != tt.wantError {
				t.Errorf("parsePCIDeviceIDs() error = %v, wantError %v", err, tt.wantError)
			}
		})
	}
}

func TestCheckArgs(t *testing.T) {
	tcases := []struct {
		name         string
		expectErrStr string
		options      cliOptions
	}{
		{
			name: "bad sharedDevNum",
			options: cliOptions{
				sharedDevNum:              0,
				preferredAllocationPolicy: "none",
				monitoringMode:            "single",
			},
			expectErrStr: "the number of containers sharing the same GPU must greater than zero",
		},
		{
			name: "valid allow IDs",
			options: cliOptions{
				allowIDs:                  "0x1234,0x5678",
				sharedDevNum:              1,
				preferredAllocationPolicy: "none",
				monitoringMode:            "single",
				xpumdUnhealthySeverity:    "critical",
			},
			expectErrStr: "",
		},
		{
			name: "valid deny IDs",
			options: cliOptions{
				denyIDs:                   "0x1234,0x5678",
				sharedDevNum:              1,
				preferredAllocationPolicy: "none",
				monitoringMode:            "single",
				xpumdUnhealthySeverity:    "critical",
			},
			expectErrStr: "",
		},
		{
			name: "both allow and deny IDs",
			options: cliOptions{
				allowIDs:                  "0x1234",
				denyIDs:                   "0x5678",
				sharedDevNum:              1,
				preferredAllocationPolicy: "none",
				monitoringMode:            "single",
			},
			expectErrStr: "cannot use both allow-ids and deny-ids options at the same time",
		},
		{
			name: "invalid allow ID format",
			options: cliOptions{
				allowIDs:                  "0x1234,abcd",
				sharedDevNum:              1,
				preferredAllocationPolicy: "none",
				monitoringMode:            "single",
			},
			expectErrStr: "invalid PCI ID: abcd",
		},
		{
			name: "invalid deny ID format",
			options: cliOptions{
				denyIDs:                   "0x1234,abcd",
				sharedDevNum:              1,
				preferredAllocationPolicy: "none",
				monitoringMode:            "single",
			},
			expectErrStr: "invalid PCI ID: abcd",
		},
		{
			name: "no allow or deny IDs",
			options: cliOptions{
				allowIDs:                  "",
				denyIDs:                   "",
				sharedDevNum:              1,
				preferredAllocationPolicy: "none",
				monitoringMode:            "single",
				xpumdUnhealthySeverity:    "critical",
			},
			expectErrStr: "",
		},
		{
			name: "bad allocation policy",
			options: cliOptions{
				allowIDs:                  "",
				denyIDs:                   "",
				sharedDevNum:              1,
				preferredAllocationPolicy: "",
				monitoringMode:            "single",
			},
			expectErrStr: "invalid value for preferredAllocationPolicy",
		},
		{
			name: "health and xpumd at the same time",
			options: cliOptions{
				allowIDs:                  "",
				denyIDs:                   "",
				sharedDevNum:              1,
				preferredAllocationPolicy: "none",
				monitoringMode:            "single",
				healthManagement:          true,
				xpumdEndpoint:             "/foo/bar/socket.sock",
			},
			expectErrStr: "cannot use both Level-Zero sidecar and xpumd for health management",
		},
		{
			name: "levelzero health",
			options: cliOptions{
				allowIDs:                  "",
				denyIDs:                   "",
				sharedDevNum:              1,
				preferredAllocationPolicy: "none",
				monitoringMode:            "single",
				xpumdUnhealthySeverity:    "critical",
				healthManagement:          true,
				xpumdEndpoint:             "",
			},
			expectErrStr: "",
		},
		{
			name: "xpumd health",
			options: cliOptions{
				allowIDs:                  "",
				denyIDs:                   "",
				sharedDevNum:              1,
				preferredAllocationPolicy: "none",
				monitoringMode:            "single",
				healthManagement:          false,
				xpumdEndpoint:             "/foo/bar/socket.sock",
				xpumdUnhealthySeverity:    "critical",
				globalTempLimit:           100,
				memoryTempLimit:           100,
				gpuTempLimit:              100,
			},
			expectErrStr: "",
		},
		{
			name: "xpumd health error with temp limit",
			options: cliOptions{
				allowIDs:                  "",
				denyIDs:                   "",
				sharedDevNum:              1,
				preferredAllocationPolicy: "none",
				monitoringMode:            "single",
				healthManagement:          false,
				xpumdEndpoint:             "/foo/bar/socket.sock",
				globalTempLimit:           50,
				memoryTempLimit:           50,
				gpuTempLimit:              50,
			},
			expectErrStr: "temperature limits do not work with xpumd health source",
		},
		{
			name: "xpumd invalid health severity",
			options: cliOptions{
				allowIDs:                  "",
				denyIDs:                   "",
				sharedDevNum:              1,
				preferredAllocationPolicy: "none",
				monitoringMode:            "single",
				healthManagement:          false,
				xpumdEndpoint:             "/foo/bar/socket.sock",
				xpumdUnhealthySeverity:    "foobar",
				globalTempLimit:           100,
				memoryTempLimit:           100,
				gpuTempLimit:              100,
			},
			expectErrStr: "invalid value for xpumd-unhealthy-severity, valid values: failed, critical, warning",
		},
		{
			name: "wsl",
			options: cliOptions{
				allowIDs:                  "",
				denyIDs:                   "",
				sharedDevNum:              1,
				preferredAllocationPolicy: "none",
				monitoringMode:            "single",
				xpumdUnhealthySeverity:    "critical",
				wslScan:                   true,
			},
			expectErrStr: "",
		},
		{
			name: "wsl error with monitoring",
			options: cliOptions{
				allowIDs:                  "",
				denyIDs:                   "",
				sharedDevNum:              1,
				preferredAllocationPolicy: "none",
				monitoringMode:            "single",
				enableMonitoring:          true,
				xpumdUnhealthySeverity:    "critical",
				wslScan:                   true,
			},
			expectErrStr: "monitoring is not supported within WSL",
		},
		{
			name: "wsl error with health",
			options: cliOptions{
				allowIDs:                  "",
				denyIDs:                   "",
				sharedDevNum:              1,
				preferredAllocationPolicy: "none",
				monitoringMode:            "single",
				healthManagement:          true,
				wslScan:                   true,
			},
			expectErrStr: "health management is not supported within WSL",
		},
		{
			name: "invalid monitoring mode",
			options: cliOptions{
				allowIDs:                  "",
				denyIDs:                   "",
				sharedDevNum:              1,
				preferredAllocationPolicy: "none",
				monitoringMode:            "foobar",
				healthManagement:          true,
				wslScan:                   true,
			},
			expectErrStr: "invalid value for monitoring-mode, valid values",
		},
	}

	for _, tc := range tcases {
		t.Run(tc.name, func(t *testing.T) {
			ret := checkArgs(tc.options)
			if tc.expectErrStr == "" && ret != nil {
				t.Errorf("checkArgs() return unexpected error: %v", ret)
			}
			if tc.expectErrStr != "" && ret == nil {
				t.Errorf("checkArgs() expected error containing %q, got nil", tc.expectErrStr)
			}
			if tc.expectErrStr != "" && ret != nil && !strings.Contains(ret.Error(), tc.expectErrStr) {
				t.Errorf("checkArgs() return error = %v, expected error containing %q", ret, tc.expectErrStr)
			}
		})
	}
}

func createCardSysFsWithMeiEntries(t *testing.T, cardPath string, meiSysfsDirsForCard []string) {
	for _, meiSysFsDir := range meiSysfsDirsForCard {
		if err := os.MkdirAll(path.Join(cardPath, meiSysFsDir), 0750); err != nil {
			t.Fatalf("can't create sysfs dir %s: %+v", meiSysFsDir, err)
		}
	}
}

func createMeiDevFiles(t *testing.T, devfsDir string, meiDevNodes, meiDevFiles []string) {
	if err := os.MkdirAll(devfsDir, 0750); err != nil {
		t.Fatalf("can't create devfs dir: %+v", err)
	}

	// Unprivileged tests can't mknod, so point the nodes to an existing character device.
	for _, node := range meiDevNodes {
		if err := os.Symlink("/dev/null", path.Join(devfsDir, node)); err != nil {
			t.Fatalf("can't create devfs node %s: %+v", node, err)
		}
	}

	for _, file := range meiDevFiles {
		if err := os.WriteFile(path.Join(devfsDir, file), []byte{}, 0600); err != nil {
			t.Fatalf("can't create devfs file %s: %+v", file, err)
		}
	}
}

func TestCreateMeiDeviceSpecs(t *testing.T) {
	tcases := []struct {
		name          string
		meiSysfsDirs  []string
		meiDevNodes   []string
		meiDevFiles   []string
		expectedCount int
		usePrefix     bool
	}{
		{
			name:          "no mei sysfs entries",
			expectedCount: 0,
		},
		{
			name:          "one mei device",
			meiSysfsDirs:  []string{"device/xe.mei-gscfi.1024/mei/mei1"},
			meiDevNodes:   []string{"mei1"},
			expectedCount: 1,
		},
		{
			name: "two mei devices from separate i915.mei-* dirs",
			meiSysfsDirs: []string{
				"device/i915.mei-gscfi.1024/mei/mei1",
				"device/i915.mei-gscfi.1025/mei/mei2",
			},
			meiDevNodes:   []string{"mei1", "mei2"},
			expectedCount: 2,
		},
		{
			name: "mei sysfs entry without device node",
			meiSysfsDirs: []string{
				"device/xe.mei-gscfi.1024/mei/mei1",
				"device/xe.mei-gscfi.1025/mei/mei2",
			},
			meiDevNodes:   []string{"mei2"},
			expectedCount: 1,
		},
		{
			name:          "mei device file is not a character device",
			meiSysfsDirs:  []string{"device/xe.mei-gscfi.1024/mei/mei1"},
			meiDevFiles:   []string{"mei1"},
			expectedCount: 0,
		},
		{
			name:          "prefix is removed from host path",
			usePrefix:     true,
			meiSysfsDirs:  []string{"device/xe.mei-gscfi.1024/mei/mei1"},
			meiDevNodes:   []string{"mei1"},
			expectedCount: 1,
		},
	}

	for _, tc := range tcases {
		t.Run(tc.name, func(t *testing.T) {
			root, err := os.MkdirTemp("", "test_mei_specs")
			if err != nil {
				t.Fatalf("can't create temporary directory: %+v", err)
			}

			defer os.RemoveAll(root)

			cardPath := path.Join(root, "card0")
			devfsDir := path.Join(root, "dev")
			sysfsDir := path.Join(root, "sys")

			createCardSysFsWithMeiEntries(t, cardPath, tc.meiSysfsDirs)
			createMeiDevFiles(t, devfsDir, tc.meiDevNodes, tc.meiDevFiles)

			expectedDevfsDir := devfsDir
			prefix := ""

			// With the test root as prefix, host paths are relative to the root.
			if tc.usePrefix {
				prefix = root
				expectedDevfsDir = "/dev"
			}

			plugin := newDevicePlugin(sysfsDir, devfsDir, cliOptions{sharedDevNum: 1, prefix: prefix})

			specs := plugin.createMeiDeviceSpecs(cardPath)

			if len(specs) != tc.expectedCount {
				t.Errorf("expected %d MEI device specs, got %d: %+v", tc.expectedCount, len(specs), specs)
			}

			//nolint: govet
			for _, spec := range specs {
				if !strings.HasPrefix(spec.HostPath, expectedDevfsDir+"/") {
					t.Errorf("MEI device spec path '%q' does not start with devfs dir '%q'", spec.HostPath, expectedDevfsDir)
				}

				if spec.ContainerPath != spec.HostPath {
					t.Errorf("MEI device spec ContainerPath '%q' != HostPath '%q'", spec.ContainerPath, spec.HostPath)
				}

				if spec.Permissions != "rw" {
					t.Errorf("MEI device spec permissions '%q', expected 'rw'", spec.Permissions)
				}
			}
		})
	}
}

// recordingNotifier records the device trees a scan publishes without stopping
// the scan loop.
type recordingNotifier struct {
	trees []dpapi.DeviceTree
}

func (n *recordingNotifier) Notify(newDeviceTree dpapi.DeviceTree) {
	n.trees = append(n.trees, newDeviceTree)
}

// A scan that cannot read sysfs must not publish a tree at all. Notify reads a
// device type missing from the tree as that type having disappeared, so
// publishing an empty tree deregisters every GPU on the node until a later scan
// succeeds, even though the plugin meant to retry.
func TestSysFsGpuScanKeepsDevicesWhenScanFails(t *testing.T) {
	dp := newDevicePlugin("/nonexistent-sysfs", "", cliOptions{sharedDevNum: 1, preferredAllocationPolicy: "none"})
	dp.scanTicker = time.NewTicker(10 * time.Millisecond)

	notifier := &recordingNotifier{}

	done := make(chan error, 1)

	go func() { done <- dp.sysFsGpuScan(notifier) }()

	time.Sleep(50 * time.Millisecond)
	dp.scanDone <- true

	if err := <-done; err != nil {
		t.Errorf("scan loop returned an error: %+v", err)
	}

	for i, tree := range notifier.trees {
		if tree == nil {
			t.Errorf("update %d published a nil device tree", i)
		}
	}

	if len(notifier.trees) != 0 {
		t.Errorf("expected no device tree while scans fail, got %d", len(notifier.trees))
	}
}
