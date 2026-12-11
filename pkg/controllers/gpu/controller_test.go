// Copyright 2021 Intel Corporation. All Rights Reserved.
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

// Package gpu contains GPU specific reconciliation logic.
package gpu

import (
	"reflect"
	"testing"

	"github.com/google/go-cmp/cmp"
	apps "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	devicepluginv1 "github.com/intel/intel-device-plugins-for-kubernetes/pkg/apis/deviceplugin/v1"
	"github.com/intel/intel-device-plugins-for-kubernetes/pkg/controllers"
)

const appLabel = "intel-gpu-plugin"

// newDaemonSetExpected creates plugin daemonset
// it's copied from the original controller code (before the usage of go:embed).
func (c *controller) newDaemonSetExpected(rawObj client.Object) *apps.DaemonSet {
	devicePlugin := rawObj.(*devicepluginv1.GpuDevicePlugin)

	yes := true
	no := false
	directoryOrCreate := v1.HostPathDirectoryOrCreate
	directory := v1.HostPathDirectory
	recursiveReadOnly := v1.RecursiveReadOnlyIfPossible
	maxUnavailable := intstr.FromInt32(1)
	maxSurge := intstr.FromInt32(0)

	daemonSet := apps.DaemonSet{
		TypeMeta: metav1.TypeMeta{
			Kind:       "DaemonSet",
			APIVersion: "apps/v1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: c.args.Namespace,
			Name:      appLabel + "-" + devicePlugin.Name,
			Labels: map[string]string{
				"app": appLabel,
			},
		},
		Spec: apps.DaemonSetSpec{
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{
					"app": appLabel,
				},
			},
			UpdateStrategy: apps.DaemonSetUpdateStrategy{
				Type: "RollingUpdate",
				RollingUpdate: &apps.RollingUpdateDaemonSet{
					MaxUnavailable: &maxUnavailable,
					MaxSurge:       &maxSurge,
				},
			},
			Template: v1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						"app": appLabel,
					},
				},
				Spec: v1.PodSpec{
					AutomountServiceAccountToken: &no,
					Containers: []v1.Container{
						{
							Name: appLabel,
							Env: []v1.EnvVar{
								{
									Name: "NODE_NAME",
									ValueFrom: &v1.EnvVarSource{
										FieldRef: &v1.ObjectFieldSelector{
											FieldPath: "spec.nodeName",
										},
									},
								},
								{
									Name: "HOST_IP",
									ValueFrom: &v1.EnvVarSource{
										FieldRef: &v1.ObjectFieldSelector{
											FieldPath: "status.hostIP",
										},
									},
								},
							},
							Args:            getPodArgs(devicePlugin),
							Image:           devicePlugin.Spec.Image,
							ImagePullPolicy: "IfNotPresent",
							SecurityContext: &v1.SecurityContext{
								SELinuxOptions: &v1.SELinuxOptions{
									Type: "container_device_plugin_t",
								},
								ReadOnlyRootFilesystem:   &yes,
								AllowPrivilegeEscalation: &no,
								Capabilities:             &v1.Capabilities{Drop: []v1.Capability{"ALL"}},
								SeccompProfile:           &v1.SeccompProfile{Type: v1.SeccompProfileTypeRuntimeDefault},
							},
							Resources: v1.ResourceRequirements{
								Limits: v1.ResourceList{
									v1.ResourceCPU:    resource.MustParse("100m"),
									v1.ResourceMemory: resource.MustParse("115Mi"),
								},
								Requests: v1.ResourceList{
									v1.ResourceCPU:    resource.MustParse("40m"),
									v1.ResourceMemory: resource.MustParse("45Mi"),
								},
							},
							VolumeMounts: []v1.VolumeMount{
								{
									Name:              "devfs",
									MountPath:         "/host/dev",
									ReadOnly:          true,
									RecursiveReadOnly: &recursiveReadOnly,
								},
								{
									Name:      "kubeletsockets",
									MountPath: "/var/lib/kubelet/device-plugins",
								},
								{
									Name:      "cdipath",
									MountPath: "/var/run/cdi",
								},
							},
						},
					},
					NodeSelector: map[string]string{"kubernetes.io/arch": "amd64"},
					Volumes: []v1.Volume{
						{
							Name: "devfs",
							VolumeSource: v1.VolumeSource{
								HostPath: &v1.HostPathVolumeSource{
									Path: "/dev",
									Type: &directory,
								},
							},
						},
						{
							Name: "kubeletsockets",
							VolumeSource: v1.VolumeSource{
								HostPath: &v1.HostPathVolumeSource{
									Path: "/var/lib/kubelet/device-plugins",
								},
							},
						},
						{
							Name: "cdipath",
							VolumeSource: v1.VolumeSource{
								HostPath: &v1.HostPathVolumeSource{
									Path: "/var/run/cdi",
									Type: &directoryOrCreate,
								},
							},
						},
					},
				},
			},
		},
	}

	if len(c.args.ImagePullSecretName) > 0 {
		daemonSet.Spec.Template.Spec.ImagePullSecrets = []v1.LocalObjectReference{
			{Name: c.args.ImagePullSecretName},
		}
	}

	return &daemonSet
}

func (c *controller) updateDaemonSetExpected(rawObj client.Object, ds *apps.DaemonSet) {
	dp := rawObj.(*devicepluginv1.GpuDevicePlugin)

	ds.Spec.Template.Spec.Containers[0].Args = getPodArgs(dp)
}

// Test that GPU daemonsets created by using go:embed
// are equal to the expected daemonsets.
func TestNewDamonSetGPU(t *testing.T) {
	tcases := []struct {
		name string
	}{
		{
			"plugin as is",
		},
	}

	c := &controller{}

	for _, tc := range tcases {
		plugin := &devicepluginv1.GpuDevicePlugin{}

		plugin.Name = "new-gpu-cr-testing"

		t.Run(tc.name, func(t *testing.T) {
			expected := c.newDaemonSetExpected(plugin)
			actual := c.NewDaemonSet(plugin)

			if !reflect.DeepEqual(expected, actual) {
				t.Errorf("expected and actuall daemonsets differ: %+s", cmp.Diff(expected, actual))
			}
		})
	}
}

func TestNewDamonSetGPUWithSecret(t *testing.T) {
	c := &controller{
		args: controllers.ControllerOptions{
			ImagePullSecretName: "mysecret",
		},
	}

	plugin := &devicepluginv1.GpuDevicePlugin{}
	plugin.Name = "new-gpu-cr-testing"

	expected := c.newDaemonSetExpected(plugin)
	actual := c.NewDaemonSet(plugin)

	if !reflect.DeepEqual(expected, actual) {
		t.Errorf("expected and actual daemonsets with secret differ: %+s", cmp.Diff(expected, actual))
	}
}

func TestUpdateDamonSetGPU(t *testing.T) {
	tcases := []struct {
		name        string
		sharedCount int
	}{
		{
			"shared dev num as 5",
			5,
		},
	}

	c := &controller{}

	for _, tc := range tcases {
		before := &devicepluginv1.GpuDevicePlugin{}
		before.Name = "update-gpu-cr-testing"

		before.Spec.SharedDevNum = 1

		after := &devicepluginv1.GpuDevicePlugin{}
		after.Name = "update-gpu-cr-testing"

		after.Spec.SharedDevNum = tc.sharedCount

		t.Run(tc.name, func(t *testing.T) {
			expected := c.newDaemonSetExpected(before)
			actual := c.NewDaemonSet(before)

			if !reflect.DeepEqual(expected, actual) {
				t.Errorf("expected and actual daemonsets differ: %+s", cmp.Diff(expected, actual))
			}

			updated := c.UpdateDaemonSet(after, actual)
			if updated == false {
				t.Error("daemonset didn't update while it should have")
			}
			c.updateDaemonSetExpected(after, expected)

			if !reflect.DeepEqual(expected, actual) {
				t.Errorf("updated expected and actual daemonsets differ: %+s", cmp.Diff(expected, actual))
			}
		})
	}
}

// TestUpdateDaemonSetGPUVolumes verifies that a DaemonSet created by an
// older operator (0.37.1: /dev/dri and /sys/class/drm mounts) gets its
// volumes and mounts synced with the current template.
func TestUpdateDaemonSetGPUVolumes(t *testing.T) {
	c := &controller{}

	for _, initImage := range []string{"", "intel/intel-gpu-initcontainer:devel"} {
		t.Run("initimage="+initImage, func(t *testing.T) {
			dp := &devicepluginv1.GpuDevicePlugin{}
			dp.Name = "gpu-upgrade-testing"
			dp.Spec.InitImage = initImage

			expected := c.NewDaemonSet(dp)
			ds := expected.DeepCopy()

			spec := &ds.Spec.Template.Spec
			spec.Containers[0].VolumeMounts = []v1.VolumeMount{
				{Name: "devfs", MountPath: "/dev/dri", ReadOnly: true},
				{Name: "sysfsdrm", MountPath: "/sys/class/drm", ReadOnly: true},
				{Name: "kubeletsockets", MountPath: "/var/lib/kubelet/device-plugins"},
				{Name: "cdipath", MountPath: "/var/run/cdi"},
			}

			volumes := []v1.Volume{
				{Name: "devfs", VolumeSource: v1.VolumeSource{HostPath: &v1.HostPathVolumeSource{Path: "/dev/dri"}}},
				{Name: "sysfsdrm", VolumeSource: v1.VolumeSource{HostPath: &v1.HostPathVolumeSource{Path: "/sys/class/drm"}}},
			}

			for _, vol := range spec.Volumes {
				if vol.Name != "devfs" {
					volumes = append(volumes, vol)
				}
			}

			spec.Volumes = volumes

			// Should update volumes and mounts to match the new simpler template.
			if !c.UpdateDaemonSet(dp, ds) {
				t.Fatal("daemonset with old volumes wasn't updated")
			}

			if !reflect.DeepEqual(expected.Spec.Template.Spec, ds.Spec.Template.Spec) {
				t.Errorf("updated daemonset differs from expected: %s", cmp.Diff(expected.Spec.Template.Spec, ds.Spec.Template.Spec))
			}

			// Simulate API server defaulting; it must not trigger a new update.
			unset := v1.HostPathUnset

			for i := range ds.Spec.Template.Spec.Volumes {
				if hp := ds.Spec.Template.Spec.Volumes[i].HostPath; hp != nil && hp.Type == nil {
					hp.Type = &unset
				}
			}

			// Tests that the volume update above doesn't trigger a new update.
			if c.UpdateDaemonSet(dp, ds) {
				t.Error("up-to-date daemonset was updated")
			}
		})
	}
}

// TestUpdateDaemonSetGPURemoveInitImage verifies that dropping the init image
// from the CR also removes the init container's nfd-sources volume.
func TestUpdateDaemonSetGPURemoveInitImage(t *testing.T) {
	c := &controller{}

	dp := &devicepluginv1.GpuDevicePlugin{}
	dp.Name = "gpu-initimage-testing"
	dp.Spec.InitImage = "intel/intel-gpu-initcontainer:devel"

	ds := c.NewDaemonSet(dp)

	dp.Spec.InitImage = ""
	expected := c.NewDaemonSet(dp)

	if !c.UpdateDaemonSet(dp, ds) {
		t.Fatal("daemonset wasn't updated after init image removal")
	}

	if !reflect.DeepEqual(expected.Spec.Template.Spec, ds.Spec.Template.Spec) {
		t.Errorf("updated daemonset differs from expected: %s", cmp.Diff(expected.Spec.Template.Spec, ds.Spec.Template.Spec))
	}
}

// TestUpdateDaemonSetGPULeftoverNfdSources verifies that an nfd-sources
// volume left behind by an older operator (which removed the init container
// but not its volume) is cleaned up even when all other volumes match.
func TestUpdateDaemonSetGPULeftoverNfdSources(t *testing.T) {
	c := &controller{}

	dp := &devicepluginv1.GpuDevicePlugin{}
	dp.Name = "gpu-leftover-testing"

	expected := c.NewDaemonSet(dp)
	ds := expected.DeepCopy()

	addVolumeIfMissing(&ds.Spec.Template.Spec, "nfd-sources", "/etc/kubernetes/node-feature-discovery/source.d/", v1.HostPathDirectoryOrCreate)

	if !c.UpdateDaemonSet(dp, ds) {
		t.Fatal("daemonset with leftover nfd-sources volume wasn't updated")
	}

	if !reflect.DeepEqual(expected.Spec.Template.Spec, ds.Spec.Template.Spec) {
		t.Errorf("updated daemonset differs from expected: %s", cmp.Diff(expected.Spec.Template.Spec, ds.Spec.Template.Spec))
	}
}
