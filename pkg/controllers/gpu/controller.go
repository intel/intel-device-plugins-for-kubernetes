// Copyright 2020-2022 Intel Corporation. All Rights Reserved.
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
	"context"
	"reflect"
	"slices"
	"strconv"
	"strings"

	apps "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/reference"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/intel/intel-device-plugins-for-kubernetes/deployments"
	devicepluginv1 "github.com/intel/intel-device-plugins-for-kubernetes/pkg/apis/deviceplugin/v1"
	"github.com/intel/intel-device-plugins-for-kubernetes/pkg/controllers"
	"github.com/pkg/errors"
)

const (
	ownerKey = ".metadata.controller.gpu"
)

var defaultNodeSelector = deployments.GPUPluginDaemonSet().Spec.Template.Spec.NodeSelector

// +kubebuilder:rbac:groups=deviceplugin.intel.com,resources=gpudeviceplugins,verbs=get;list;watch;update
// +kubebuilder:rbac:groups=deviceplugin.intel.com,resources=gpudeviceplugins/status,verbs=get;update
// +kubebuilder:rbac:groups=deviceplugin.intel.com,resources=gpudeviceplugins/finalizers,verbs=update

// SetupReconciler creates a new reconciler for GpuDevicePlugin objects.
func SetupReconciler(mgr ctrl.Manager, args controllers.ControllerOptions) error {
	c := &controller{scheme: mgr.GetScheme(), args: args}
	if err := controllers.SetupWithManager(mgr, c, devicepluginv1.GroupVersion.String(), "GpuDevicePlugin", ownerKey, args); err != nil {
		return err
	}

	if args.WithWebhook {
		return (&devicepluginv1.GpuDevicePlugin{}).SetupWebhookWithManager(mgr)
	}

	return nil
}

type controller struct {
	scheme *runtime.Scheme
	args   controllers.ControllerOptions
}

func (c *controller) CreateEmptyObject() client.Object {
	return &devicepluginv1.GpuDevicePlugin{}
}

func (c *controller) Upgrade(ctx context.Context, obj client.Object) bool {
	dp := obj.(*devicepluginv1.GpuDevicePlugin)
	return controllers.UpgradeImages(ctx, &dp.Spec.Image, &dp.Spec.InitImage)
}

func (c *controller) NewDaemonSet(rawObj client.Object) *apps.DaemonSet {
	devicePlugin := rawObj.(*devicepluginv1.GpuDevicePlugin)

	daemonSet := deployments.GPUPluginDaemonSet()
	daemonSet.Name = controllers.SuffixedName(daemonSet.Name, devicePlugin.Name)

	if len(devicePlugin.Spec.NodeSelector) > 0 {
		daemonSet.Spec.Template.Spec.NodeSelector = devicePlugin.Spec.NodeSelector
	}

	if devicePlugin.Spec.Tolerations != nil {
		daemonSet.Spec.Template.Spec.Tolerations = devicePlugin.Spec.Tolerations
	}

	daemonSet.ObjectMeta.Namespace = c.args.Namespace
	daemonSet.Spec.Template.Spec.Containers[0].Args = getPodArgs(devicePlugin)
	daemonSet.Spec.Template.Spec.Containers[0].Image = devicePlugin.Spec.Image

	if len(c.args.ImagePullSecretName) > 0 {
		daemonSet.Spec.Template.Spec.ImagePullSecrets = []v1.LocalObjectReference{
			{Name: c.args.ImagePullSecretName},
		}
	}

	if devicePlugin.Spec.InitImage == "" {
		daemonSet.Spec.Template.Spec.InitContainers = nil
		daemonSet.Spec.Template.Spec.Volumes = removeVolume(daemonSet.Spec.Template.Spec.Volumes, "nfd-sources")
	} else {
		setInitContainer(&daemonSet.Spec.Template.Spec, devicePlugin.Spec.InitImage)
	}

	return daemonSet
}

func addVolumeIfMissing(spec *v1.PodSpec, name, path string, hpType v1.HostPathType) {
	for _, vol := range spec.Volumes {
		if vol.Name == name {
			return
		}
	}

	spec.Volumes = append(spec.Volumes, v1.Volume{
		Name: name,
		VolumeSource: v1.VolumeSource{
			HostPath: &v1.HostPathVolumeSource{
				Path: path,
				Type: &hpType,
			},
		},
	})
}

func setInitContainer(spec *v1.PodSpec, imageName string) {
	yes := true
	spec.InitContainers = []v1.Container{
		{
			Image:           imageName,
			ImagePullPolicy: "IfNotPresent",
			Name:            "intel-gpu-initcontainer",
			SecurityContext: &v1.SecurityContext{
				SELinuxOptions: &v1.SELinuxOptions{
					Type: "container_device_plugin_init_t",
				},
				ReadOnlyRootFilesystem: &yes,
			},
			VolumeMounts: []v1.VolumeMount{
				{
					MountPath: "/etc/kubernetes/node-feature-discovery/source.d/",
					Name:      "nfd-sources",
				},
			},
		}}
	addVolumeIfMissing(spec, "nfd-sources", "/etc/kubernetes/node-feature-discovery/source.d/", v1.HostPathDirectoryOrCreate)
}

func removeVolume(volumes []v1.Volume, name string) []v1.Volume {
	return slices.DeleteFunc(slices.Clone(volumes), func(vol v1.Volume) bool {
		return vol.Name == name
	})
}

func processInitContainer(ds *apps.DaemonSet, dp *devicepluginv1.GpuDevicePlugin) bool {
	initContainers := ds.Spec.Template.Spec.InitContainers

	if dp.Spec.InitImage == "" {
		if initContainers != nil {
			ds.Spec.Template.Spec.InitContainers = nil
			ds.Spec.Template.Spec.Volumes = removeVolume(ds.Spec.Template.Spec.Volumes, "nfd-sources")

			return true
		}
	} else if len(initContainers) != 1 || initContainers[0].Image != dp.Spec.InitImage {
		setInitContainer(&ds.Spec.Template.Spec, dp.Spec.InitImage)

		return true
	}

	return false
}

func processNodeSelector(ds *apps.DaemonSet, dp *devicepluginv1.GpuDevicePlugin) bool {
	if len(dp.Spec.NodeSelector) > 0 {
		if !reflect.DeepEqual(ds.Spec.Template.Spec.NodeSelector, dp.Spec.NodeSelector) {
			ds.Spec.Template.Spec.NodeSelector = dp.Spec.NodeSelector

			return true
		}
	} else if !reflect.DeepEqual(ds.Spec.Template.Spec.NodeSelector, defaultNodeSelector) {
		ds.Spec.Template.Spec.NodeSelector = defaultNodeSelector

		return true
	}

	return false
}

func volumesMatch(current, desired []v1.Volume) bool {
	byName := make(map[string]string, len(current))

	volumeHostPath := func(vol *v1.Volume) string {
		if vol.HostPath == nil {
			return ""
		}

		return vol.HostPath.Path
	}

	for i := range current {
		byName[current[i].Name] = volumeHostPath(&current[i])
	}

	if len(byName) != len(desired) {
		return false
	}

	for i := range desired {
		path, ok := byName[desired[i].Name]
		if !ok || path != volumeHostPath(&desired[i]) {
			return false
		}
	}

	return true
}

func volumeMountsMatch(current, desired []v1.VolumeMount) bool {
	if len(current) != len(desired) {
		return false
	}

	for i := range desired {
		if current[i].Name != desired[i].Name ||
			current[i].MountPath != desired[i].MountPath ||
			current[i].ReadOnly != desired[i].ReadOnly {
			return false
		}
	}

	return true
}

// processVolumes syncs the plugin container's volume mounts and the pod's
// volumes with the DaemonSet template. This is needed when the operator is
// upgraded and the template's mounts have changed, e.g. 0.37.1 -> 0.37.2
// moved host's /dev/dri to /host/dev. Only the fields set by the template are
// compared so that API server defaulting doesn't trigger endless updates.
// The init container's nfd-sources volume is part of the desired state only
// when an init image is set, so a leftover one gets removed.
func processVolumes(ds *apps.DaemonSet, dp *devicepluginv1.GpuDevicePlugin) bool {
	tmpl := deployments.GPUPluginDaemonSet().Spec.Template.Spec
	spec := &ds.Spec.Template.Spec

	desired := v1.PodSpec{Volumes: tmpl.Volumes}
	if dp.Spec.InitImage != "" {
		addVolumeIfMissing(&desired, "nfd-sources", "/etc/kubernetes/node-feature-discovery/source.d/", v1.HostPathDirectoryOrCreate)
	}

	if volumesMatch(spec.Volumes, desired.Volumes) &&
		volumeMountsMatch(spec.Containers[0].VolumeMounts, tmpl.Containers[0].VolumeMounts) {
		return false
	}

	spec.Volumes = desired.Volumes
	spec.Containers[0].VolumeMounts = tmpl.Containers[0].VolumeMounts

	return true
}

func (c *controller) UpdateDaemonSet(rawObj client.Object, ds *apps.DaemonSet) (updated bool) {
	dp := rawObj.(*devicepluginv1.GpuDevicePlugin)

	if ds.Spec.Template.Spec.Containers[0].Image != dp.Spec.Image {
		ds.Spec.Template.Spec.Containers[0].Image = dp.Spec.Image
		updated = true
	}

	if processVolumes(ds, dp) {
		updated = true
	}

	if processInitContainer(ds, dp) {
		updated = true
	}

	if processNodeSelector(ds, dp) {
		updated = true
	}

	newargs := getPodArgs(dp)
	oldArgString := strings.Join(ds.Spec.Template.Spec.Containers[0].Args, " ")

	if oldArgString != strings.Join(newargs, " ") {
		ds.Spec.Template.Spec.Containers[0].Args = newargs
		updated = true
	}

	if controllers.HasTolerationsChanged(ds.Spec.Template.Spec.Tolerations, dp.Spec.Tolerations) {
		ds.Spec.Template.Spec.Tolerations = dp.Spec.Tolerations
		updated = true
	}

	return updated
}

func (c *controller) UpdateStatus(rawObj client.Object, ds *apps.DaemonSet, nodeNames []string) (updated bool, err error) {
	dp := rawObj.(*devicepluginv1.GpuDevicePlugin)

	dsRef, err := reference.GetReference(c.scheme, ds)
	if err != nil {
		return false, errors.Wrap(err, "unable to make reference to controlled daemon set")
	}

	if dp.Status.ControlledDaemonSet.UID != dsRef.UID {
		dp.Status.ControlledDaemonSet = *dsRef
		updated = true
	}

	if dp.Status.DesiredNumberScheduled != ds.Status.DesiredNumberScheduled {
		dp.Status.DesiredNumberScheduled = ds.Status.DesiredNumberScheduled
		updated = true
	}

	if dp.Status.NumberReady != ds.Status.NumberReady {
		dp.Status.NumberReady = ds.Status.NumberReady
		updated = true
	}

	if strings.Join(dp.Status.NodeNames, ",") != strings.Join(nodeNames, ",") {
		dp.Status.NodeNames = nodeNames
		updated = true
	}

	return updated, nil
}

func getPodArgs(gdp *devicepluginv1.GpuDevicePlugin) []string {
	args := make([]string, 0, 8)

	// Add verbose and prefix defaults.
	args = append(args, "-v", strconv.Itoa(gdp.Spec.LogLevel), "-prefix=/host")

	if gdp.Spec.EnableMonitoring {
		args = append(args, "-enable-monitoring")

		if gdp.Spec.MonitoringMode != "" {
			args = append(args, "-monitoring-mode="+gdp.Spec.MonitoringMode)
		}
	}

	if gdp.Spec.SharedDevNum > 0 {
		args = append(args, "-shared-dev-num", strconv.Itoa(gdp.Spec.SharedDevNum))
	} else {
		args = append(args, "-shared-dev-num", "1")
	}

	if gdp.Spec.PreferredAllocationPolicy != "" {
		args = append(args, "-allocation-policy", gdp.Spec.PreferredAllocationPolicy)
	} else {
		args = append(args, "-allocation-policy", "none")
	}

	if gdp.Spec.AllowIDs != "" {
		args = append(args, "-allow-ids", gdp.Spec.AllowIDs)
	}

	if gdp.Spec.DenyIDs != "" {
		args = append(args, "-deny-ids", gdp.Spec.DenyIDs)
	}

	if gdp.Spec.ByPathMode != "" {
		args = append(args, "-bypath", gdp.Spec.ByPathMode)
	}

	return args
}
