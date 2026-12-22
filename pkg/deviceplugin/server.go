// Copyright 2017 Intel Corporation. All Rights Reserved.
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

package deviceplugin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"errors"

	"github.com/fsnotify/fsnotify"
	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials/insecure"
	"tags.cncf.io/container-device-interface/pkg/cdi"
	cdispec "tags.cncf.io/container-device-interface/specs-go"

	"k8s.io/klog/v2"
	pluginapi "k8s.io/kubelet/pkg/apis/deviceplugin/v1beta1"
)

type serverState int

// Server state.
const (
	uninitialized serverState = iota
	serving
	terminating

	CDIVersion = "0.5.0" // Kubernetes 1.27 / CRI-O 1.27 / Containerd 1.7 use this version.
	CDIDir     = "/var/run/cdi"
	CDIVendor  = "intel.cdi.k8s.io"
)

// devicePluginServer maintains a gRPC server satisfying
// pluginapi.PluginInterfaceServer interfaces.
// This internal unexposed interface simplifies unit testing.
type devicePluginServer interface {
	Serve(namespace string) error
	Stop() error
	Update(devices map[string]DeviceInfo)
}

// server implements devicePluginServer and pluginapi.PluginInterfaceServer interfaces.
type server struct {
	pluginapi.UnsafeDevicePluginServer
	grpcServer             *grpc.Server
	updatesCh              chan map[string]DeviceInfo
	devices                map[string]DeviceInfo
	allocate               allocateFunc
	postAllocate           postAllocateFunc
	preStartContainer      preStartContainerFunc
	getPreferredAllocation getPreferredAllocationFunc
	devType                string
	cdiDir                 string
	state                  serverState
	stateMutex             sync.Mutex
}

// newServer creates a new server satisfying the devicePluginServer interface.
func newServer(devType string,
	postAllocate postAllocateFunc,
	preStartContainer preStartContainerFunc,
	getPreferredAllocation getPreferredAllocationFunc,
	allocate allocateFunc) devicePluginServer {
	// updatesCh has capacity 1 so Update can replace a pending snapshot without blocking.
	return &server{
		devType:                devType,
		updatesCh:              make(chan map[string]DeviceInfo, 1),
		devices:                make(map[string]DeviceInfo),
		allocate:               allocate,
		postAllocate:           postAllocate,
		preStartContainer:      preStartContainer,
		getPreferredAllocation: getPreferredAllocation,
		state:                  uninitialized,
		cdiDir:                 CDIDir,
	}
}

func (srv *server) getDevicePluginOptions() *pluginapi.DevicePluginOptions {
	return &pluginapi.DevicePluginOptions{
		PreStartRequired:                srv.preStartContainer != nil,
		GetPreferredAllocationAvailable: srv.getPreferredAllocation != nil,
	}
}

func (srv *server) GetDevicePluginOptions(ctx context.Context, empty *pluginapi.Empty) (*pluginapi.DevicePluginOptions, error) {
	return srv.getDevicePluginOptions(), nil
}

func (srv *server) sendDevices(stream pluginapi.DevicePlugin_ListAndWatchServer) error {
	resp := new(pluginapi.ListAndWatchResponse)
	for id, device := range srv.devices {
		resp.Devices = append(resp.Devices, &pluginapi.Device{
			ID:       id,
			Health:   device.state,
			Topology: device.topology,
		})
	}

	klog.V(4).Info("Sending to kubelet", resp.Devices)

	if err := stream.Send(resp); err != nil {
		return fmt.Errorf("cannot update device list: %w", err)
	}

	return nil
}

func (srv *server) ListAndWatch(empty *pluginapi.Empty, stream pluginapi.DevicePlugin_ListAndWatchServer) error {
	klog.V(4).Info("Started ListAndWatch for", srv.devType)

	if err := srv.sendDevices(stream); err != nil {
		return err
	}

	ctx := stream.Context()
	for {
		select {
		case devices, ok := <-srv.updatesCh:
			if !ok {
				return nil
			}
			srv.devices = devices
			if err := srv.sendDevices(stream); err != nil {
				return err
			}
		case <-ctx.Done():
			return nil
		}
	}
}

func (srv *server) Allocate(ctx context.Context, rqt *pluginapi.AllocateRequest) (*pluginapi.AllocateResponse, error) {
	if srv.allocate != nil {
		response, err := srv.allocate(rqt)

		if _, ok := err.(*UseDefaultMethodError); !ok {
			return response, err
		}
	}

	response := new(pluginapi.AllocateResponse)

	for _, crqt := range rqt.ContainerRequests {
		cresp := new(pluginapi.ContainerAllocateResponse)

		cresp.Envs = map[string]string{}
		cresp.Annotations = map[string]string{}
		cresp.CdiDevices = []*pluginapi.CDIDevice{}

		for _, id := range crqt.DevicesIds {
			dev, ok := srv.devices[id]
			if !ok {
				return nil, fmt.Errorf("invalid allocation request with non-existing device %s", id)
			}

			if dev.state != pluginapi.Healthy {
				return nil, fmt.Errorf("invalid allocation request with unhealthy device %s", id)
			}

			for i := range dev.nodes {
				cresp.Devices = append(cresp.Devices, &dev.nodes[i])
			}

			for i := range dev.mounts {
				cresp.Mounts = append(cresp.Mounts, &dev.mounts[i])
			}

			maps.Copy(cresp.Envs, dev.envs)

			maps.Copy(cresp.Annotations, dev.annotations)

			if names, err := writeCdiSpecToFilesystem(dev.cdiSpec, srv.cdiDir); err == nil {
				cresp.CdiDevices = append(cresp.CdiDevices, names...)
			} else {
				klog.Errorf("CDI spec write failed: %+v", err)
			}
		}

		response.ContainerResponses = append(response.ContainerResponses, cresp)
	}

	if srv.postAllocate != nil {
		err := srv.postAllocate(response)
		if err != nil {
			return nil, err
		}
	}

	return response, nil
}

func (srv *server) PreStartContainer(ctx context.Context, rqt *pluginapi.PreStartContainerRequest) (*pluginapi.PreStartContainerResponse, error) {
	if srv.preStartContainer != nil {
		return new(pluginapi.PreStartContainerResponse), srv.preStartContainer(rqt)
	}

	return nil, errors.New("PreStartContainer() should not be called as this device plugin doesn't implement it")
}

func (srv *server) GetPreferredAllocation(ctx context.Context, rqt *pluginapi.PreferredAllocationRequest) (*pluginapi.PreferredAllocationResponse, error) {
	if srv.getPreferredAllocation != nil {
		return srv.getPreferredAllocation(rqt)
	}

	return nil, errors.New("GetPreferredAllocation should not be called as this device plugin doesn't implement it")
}

// Serve starts a gRPC server to serve pluginapi.PluginInterfaceServer interface.
func (srv *server) Serve(namespace string) error {
	return srv.setupAndServe(namespace, pluginapi.DevicePluginPath, pluginapi.KubeletSocket)
}

// Stop stops serving pluginapi.PluginInterfaceServer interface.
func (srv *server) Stop() error {
	if srv.grpcServer == nil {
		return errors.New("can't stop non-existing gRPC server. Calling Stop() before Serve()?")
	}

	srv.stateMutex.Lock()
	if srv.state == terminating {
		srv.stateMutex.Unlock()
		return nil
	}
	srv.state = terminating
	srv.stateMutex.Unlock()

	srv.grpcServer.Stop()
	close(srv.updatesCh)

	return nil
}

// Update sends updates from Manager to ListAndWatch's event loop.
func (srv *server) Update(devices map[string]DeviceInfo) {
	srv.stateMutex.Lock()
	defer srv.stateMutex.Unlock()

	if srv.state == terminating {
		return
	}

	select {
	case srv.updatesCh <- devices:
	default:
		// No ListAndWatch receiver is consuming updates (for example after a
		// stale stream ended). Keep only the latest snapshot.
		select {
		case <-srv.updatesCh:
		default:
		}
		srv.updatesCh <- devices
	}
}

func (srv *server) setState(state serverState) {
	srv.stateMutex.Lock()
	defer srv.stateMutex.Unlock()
	srv.state = state
}

func (srv *server) getState() serverState {
	srv.stateMutex.Lock()
	defer srv.stateMutex.Unlock()

	return srv.state
}

// setupAndServe binds given gRPC server to device manager, starts it and registers it with kubelet.
func (srv *server) setupAndServe(namespace string, devicePluginPath string, kubeletSocket string) error {
	resourceName := namespace + "/" + srv.devType
	pluginPrefix := namespace + "-" + srv.devType
	srv.setState(serving)

	for srv.getState() == serving {
		pluginEndpoint := pluginPrefix + ".sock"
		pluginSocket := path.Join(devicePluginPath, pluginEndpoint)

		if err := waitForServer(pluginSocket, time.Second); err == nil {
			return fmt.Errorf("socket %s is already in use", pluginSocket)
		}
		// We don't care if the plugin's socket file doesn't exist.
		_ = os.Remove(pluginSocket)

		var lc net.ListenConfig

		lis, err := lc.Listen(context.Background(), "unix", pluginSocket)
		if err != nil {
			return fmt.Errorf("failed to listen to plugin socket: %w", err)
		}

		srv.grpcServer = grpc.NewServer()
		pluginapi.RegisterDevicePluginServer(srv.grpcServer, srv)

		// Starts device plugin service.
		go func() {
			klog.V(1).Infof("Start server for %s at: %s", srv.devType, pluginSocket)

			if serveErr := srv.grpcServer.Serve(lis); serveErr != nil {
				klog.Errorf("unable to start gRPC server: %+v", serveErr)
			}
		}()

		// Wait for the server to start
		if err = waitForServer(pluginSocket, 10*time.Second); err != nil {
			return err
		}

		// Register with Kubelet.
		err = srv.registerWithKubelet(kubeletSocket, pluginEndpoint, resourceName)
		if err != nil {
			return err
		}

		klog.V(1).Infof("Device plugin for %s registered", srv.devType)

		// Kubelet removes plugin socket when it (re)starts
		// plugin must restart in this case
		if err = watchFile(pluginSocket); err != nil {
			return err
		}

		if srv.getState() == serving {
			srv.grpcServer.Stop()
			klog.V(1).Infof("Socket %s removed, restarting", pluginSocket)
		} else {
			klog.V(1).Infof("Socket %s shut down", pluginSocket)
		}
	}

	return nil
}

func watchFile(file string) error {
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return fmt.Errorf("failed to create watcher for %s: %w", file, err)
	}
	defer watcher.Close()

	err = watcher.Add(filepath.Dir(file))
	if err != nil {
		return fmt.Errorf("failed to add %s to watcher: %w", file, err)
	}

	for {
		select {
		case ev := <-watcher.Events:
			if (ev.Op == fsnotify.Remove || ev.Op == fsnotify.Rename) && ev.Name == file {
				return nil
			}
		case err := <-watcher.Errors:
			return err
		}
	}
}

func (srv *server) registerWithKubelet(kubeletSocket, pluginEndPoint, resourceName string) error {
	conn, err := grpc.NewClient(filepath.Join("unix://", kubeletSocket), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return fmt.Errorf("cannot create a gRPC client: %w", err)
	}

	defer conn.Close()

	client := pluginapi.NewRegistrationClient(conn)
	reqt := &pluginapi.RegisterRequest{
		Version:      pluginapi.Version,
		Endpoint:     pluginEndPoint,
		ResourceName: resourceName,
		Options:      srv.getDevicePluginOptions(),
	}

	_, err = client.Register(context.Background(), reqt)
	if err != nil {
		return fmt.Errorf("cannot register to kubelet service: %w", err)
	}

	return nil
}

// waitForServer checks if grpc server is alive
// by making grpc blocking connection to the server socket.
func waitForServer(socket string, timeout time.Duration) error {
	conn, err := grpc.NewClient(filepath.Join("unix://", socket), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return fmt.Errorf("cannot create a gRPC client: %w", err)
	}

	defer conn.Close()

	ctx, cancel := context.WithTimeout(context.Background(), timeout)

	defer cancel()

	// A blocking dial blocks until the clientConn is ready. Based
	// on grpc-go's DialContext() that moved to use NewClient() but
	// marked DialContext() deprecated.
	for {
		state := conn.GetState()
		if state == connectivity.Idle {
			conn.Connect()
		}

		if state == connectivity.Ready {
			return nil
		}

		if !conn.WaitForStateChange(ctx, state) {
			// ctx got timeout or canceled.
			return fmt.Errorf("failed dial context at %s: %w", socket, ctx.Err())
		}
	}
}

// Writes CDI spec to filesystem if not found from the CDI cache or if the cached
// device differs from the given one (e.g. device names were reassigned).
// Returns a list of CDI device names.
func writeCdiSpecToFilesystem(spec *cdispec.Spec, cdiDir string) ([]*pluginapi.CDIDevice, error) {
	names := make([]*pluginapi.CDIDevice, 0, 1)

	if spec == nil {
		return names, nil
	}

	cache, err := cdi.NewCache(cdi.WithAutoRefresh(false), cdi.WithSpecDirs(cdiDir))
	if err != nil {
		return nil, err
	}

	// It's expected to have one device per spec
	if len(spec.Devices) != 1 {
		return nil, os.ErrNotExist
	}

	deviceName := spec.Devices[0].Name
	fqName := fmt.Sprintf("%s=%s", spec.Kind, deviceName)

	names = append(names, &pluginapi.CDIDevice{Name: fqName})

	// The device is found in the cache and is up to date.
	if cached := cache.GetDevice(fqName); cached != nil && cdiDevicesEqual(cached.Device, &spec.Devices[0]) {
		return names, nil
	}

	// Generate filename with '/' and '=' replaced with '-'.
	specFileName := fmt.Sprintf("%s-%s.yaml", strings.ReplaceAll(spec.Kind, "/", "-"), deviceName)

	// Write spec to filesystem.
	if err := cache.WriteSpec(spec, specFileName); err != nil {
		return nil, err
	}

	// Fix access issues due to: https://github.com/cncf-tags/container-device-interface/issues/224
	if err := os.Chmod(filepath.Join(cdiDir, specFileName), 0o644); err != nil {
		return nil, err
	}

	return names, nil
}

// cdiDevicesEqual compares two CDI devices by their serialized form so that
// nil and empty fields are treated as equal.
func cdiDevicesEqual(a, b *cdispec.Device) bool {
	aj, aErr := json.Marshal(a)
	bj, bErr := json.Marshal(b)

	return aErr == nil && bErr == nil && bytes.Equal(aj, bj)
}
