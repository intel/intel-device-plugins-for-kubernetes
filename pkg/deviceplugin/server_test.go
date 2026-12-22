// Copyright 2018 Intel Corporation. All Rights Reserved.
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
	"context"
	"flag"
	"fmt"
	"net"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	cdispec "tags.cncf.io/container-device-interface/specs-go"

	"k8s.io/klog/v2"
	pluginapi "k8s.io/kubelet/pkg/apis/deviceplugin/v1beta1"

	"errors"
)

var (
	errFake = errors.New("fake error")
)

const (
	devicePluginPath = "/tmp/"
	kubeletSocket    = devicePluginPath + "kubelet-test.sock"
	namespace        = "test.intel.com"
	pluginEndpoint   = namespace + "-testdevicetype.sock"
	resourceName     = namespace + "/testdevicetype"
)

//nolint:govet
type kubeletStub struct {
	sync.Mutex
	server         *grpc.Server
	socket         string
	pluginEndpoint string
	pluginapi.UnsafeRegistrationServer
}

func init() {
	_ = flag.Set("v", "4") //Enable debug output
}

// newKubeletStub returns an initialized kubeletStub for testing purpose.
func newKubeletStub(socket string) *kubeletStub {
	return &kubeletStub{
		socket: socket,
	}
}

// newTestServer returns a server with devices for testing purposes.
func newTestServer() *server {
	return &server{
		devType: "testtype",
		devices: map[string]DeviceInfo{
			"dev1": {
				state: pluginapi.Healthy,
			},
			"dev2": {
				state: pluginapi.Healthy,
			},
		},
		updatesCh: make(chan map[string]DeviceInfo, 1),
	}
}

func startTestGRPCServer(t *testing.T, srv *server) {
	t.Helper()

	sock := filepath.Join(t.TempDir(), "device-plugin.sock")
	lis, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv.grpcServer = grpc.NewServer()
	srv.setState(serving)
	go maybeLogError(func() error { return srv.grpcServer.Serve(lis) }, "unable to start server")

	err = waitForServer(sock, time.Second)
	if err != nil {
		t.Fatalf("gRPC server not ready: %v", err)
	}
	t.Cleanup(func() { _ = srv.Stop() })
}

// Minimal implementation of deviceplugin.RegistrationServer interface

func (k *kubeletStub) Register(ctx context.Context, r *pluginapi.RegisterRequest) (*pluginapi.Empty, error) {
	k.Lock()
	defer k.Unlock()
	k.pluginEndpoint = r.Endpoint

	return &pluginapi.Empty{}, nil
}

func (k *kubeletStub) start() error {
	_ = os.Remove(k.socket)

	var lc net.ListenConfig

	s, err := lc.Listen(context.Background(), "unix", k.socket)
	if err != nil {
		return fmt.Errorf("can't listen at the socket: %w", err)
	}

	k.server = grpc.NewServer()

	pluginapi.RegisterRegistrationServer(k.server, k)

	go maybeLogError(func() error { return k.server.Serve(s) }, "unable to start server")

	// Wait till the grpcServer is ready to serve services.
	return waitForServer(k.socket, 10*time.Second)
}

func TestRegisterWithKubelet(t *testing.T) {
	pluginSocket := path.Join(devicePluginPath, pluginEndpoint)

	srv := newTestServer()

	err := srv.registerWithKubelet(kubeletSocket, pluginSocket, resourceName)
	if err == nil {
		t.Error("No error triggered when kubelet is not accessible")
	}

	kubelet := newKubeletStub(kubeletSocket)

	err = kubelet.start()
	if err != nil {
		t.Fatalf("%+v", err)
	}

	defer kubelet.server.Stop()

	err = srv.registerWithKubelet(kubeletSocket, pluginSocket, resourceName)
	if err != nil {
		t.Errorf("Can't register device plugin: %+v", err)
	}
}

func TestSetupAndServe(t *testing.T) {
	var (
		pluginSocket string
		pEndpoint    string
	)

	kubelet := newKubeletStub(kubeletSocket)
	if err := kubelet.start(); err != nil {
		t.Fatalf("unable to start kubelet stub: %+v", err)
	}

	defer kubelet.server.Stop()

	srv := newTestServer()

	defer maybeLogError(srv.Stop, "unable to stop server")

	go maybeLogError(func() error {
		return srv.setupAndServe(namespace, devicePluginPath, kubeletSocket)
	}, "unable to start server")

	// Wait till the grpcServer is ready to serve services.
	for {
		kubelet.Lock()
		pEndpoint = kubelet.pluginEndpoint
		kubelet.Unlock()

		pluginSocket = path.Join(devicePluginPath, pEndpoint)
		if pEndpoint != "" {
			if _, err := os.Stat(pluginSocket); err == nil {
				break
			}
		}

		time.Sleep(1 * time.Second)
	}

	err := srv.setupAndServe(namespace, devicePluginPath, kubeletSocket)
	if err == nil {
		t.Fatalf("Server was able to start on occupied socket %s: %+v", pluginSocket, err)
	}

	ctx := context.Background()

	conn, err := grpc.NewClient(filepath.Join("unix://", pluginSocket),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("Failed to get connection: %+v", err)
	}

	client := pluginapi.NewDevicePluginClient(conn)
	_, err = client.Allocate(ctx, &pluginapi.AllocateRequest{
		ContainerRequests: []*pluginapi.ContainerAllocateRequest{
			{
				DevicesIds: []string{"dev1", "dev2"},
			},
		},
	})

	if err != nil {
		t.Errorf("Failed to allocate device dev1: %+v", err)
	}

	_ = conn.Close()

	// Check if plugins re-registers after its socket has been removed
	kubelet.Lock()
	pEndpoint = kubelet.pluginEndpoint
	kubelet.Unlock()

	if pEndpoint == "" {
		t.Fatal("After successful Allocate() pluginEndpoint is empty")
	}

	_ = os.Remove(path.Join(devicePluginPath, pEndpoint))

	for {
		kubelet.Lock()
		pEndpoint = kubelet.pluginEndpoint
		kubelet.Unlock()

		pluginSocket = path.Join(devicePluginPath, pEndpoint)
		if pEndpoint != "" {
			if _, err = os.Stat(pluginSocket); err == nil {
				break
			}
		}

		klog.V(1).Info("No plugin socket. Waiting...")
		time.Sleep(1 * time.Second)
	}

	conn, err = grpc.NewClient(filepath.Join("unix://", pluginSocket),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("Failed to get connection: %+v", err)
	}

	client = pluginapi.NewDevicePluginClient(conn)
	_, err = client.Allocate(ctx, &pluginapi.AllocateRequest{
		ContainerRequests: []*pluginapi.ContainerAllocateRequest{
			{
				DevicesIds: []string{"dev1", "dev2"},
			},
		},
	})

	if err != nil {
		t.Errorf("Failed to allocate device dev1: %+v", err)
	}

	_ = conn.Close()
}

func TestStop(t *testing.T) {
	srv := newTestServer()
	if err := srv.Stop(); err == nil {
		t.Error("Calling Stop() before Serve() is successful")
	}
}

func TestUpdateAfterStop(t *testing.T) {
	srv := newTestServer()
	startTestGRPCServer(t, srv)

	if err := srv.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	done := make(chan struct{})
	go func() {
		for range 10 {
			srv.Update(map[string]DeviceInfo{"dev1": {state: pluginapi.Healthy}})
		}
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Update blocked after Stop")
	}

	if err := srv.Stop(); err != nil {
		t.Fatalf("second Stop: %v", err)
	}
}

func TestAllocate(t *testing.T) {
	srv := newTestServer()

	tmpRoot, err := os.MkdirTemp("", "server-allocate")
	if err != nil {
		t.Fatal("couldn't create temporary dir", err)
	}

	defer os.RemoveAll(tmpRoot)

	srv.cdiDir = tmpRoot

	tcases := []struct {
		devices           map[string]DeviceInfo
		postAllocate      func(*pluginapi.AllocateResponse) error
		name              string
		checkCdiFiles     []string
		expectedAllocated int
		expectedErr       bool
	}{
		{
			name:        "Allocate non-existing device",
			expectedErr: true,
		},
		{
			name: "Allocate unhealthy devices",
			devices: map[string]DeviceInfo{
				"dev1": {
					state: pluginapi.Unhealthy,
					nodes: []pluginapi.DeviceSpec{
						{
							HostPath:      "/dev/dev1",
							ContainerPath: "/dev/dev1",
							Permissions:   "rw",
						},
					},
				},
			},
			expectedErr: true,
		},
		{
			name: "Allocate healthy device",
			devices: map[string]DeviceInfo{
				"dev1": {
					state: pluginapi.Healthy,
					nodes: []pluginapi.DeviceSpec{
						{
							HostPath:      "/dev/dev1",
							ContainerPath: "/dev/dev1",
							Permissions:   "rw",
						},
					},
				},
			},
			expectedAllocated: 1,
		},
		{
			name: "Allocate healthy device with postAllocate hook",
			devices: map[string]DeviceInfo{
				"dev1": {
					state: pluginapi.Healthy,
					nodes: []pluginapi.DeviceSpec{
						{
							HostPath:      "/dev/dev1",
							ContainerPath: "/dev/dev1",
							Permissions:   "rw",
						},
						{
							HostPath:      "/dev/dev2",
							ContainerPath: "/dev/dev2",
							Permissions:   "rw",
						},
					},
					mounts: []pluginapi.Mount{
						{
							HostPath:      "/dev",
							ContainerPath: "/dev",
						},
						{
							HostPath:      "/mnt",
							ContainerPath: "/mnt",
						},
					},
					envs: map[string]string{
						"testname": "testvalue",
					},
				},
			},
			postAllocate: func(resp *pluginapi.AllocateResponse) error {
				return nil
			},
			expectedAllocated: 2,
		},
		{
			name: "Allocate healthy device with CDI device",
			devices: map[string]DeviceInfo{
				"dev1": {
					state: pluginapi.Healthy,
					nodes: []pluginapi.DeviceSpec{
						{
							HostPath:      "/dev/dev1",
							ContainerPath: "/dev/dev1",
							Permissions:   "rw",
						},
					},
					cdiSpec: &cdispec.Spec{
						Kind:    "intel.com/foo",
						Version: "0.5.0",
						Devices: []cdispec.Device{
							{
								Name: "dev1",
								ContainerEdits: cdispec.ContainerEdits{
									Hooks: []*cdispec.Hook{
										{
											HookName: "createRuntime",
											Path:     "/bin/my-hook",
										},
									},
								},
							},
						},
					},
				},
			},
			checkCdiFiles:     []string{filepath.Join(tmpRoot, "intel.com-foo-dev1.yaml")},
			expectedAllocated: 1,
		},
		{
			name: "Allocate healthy devices with CDI devices",
			devices: map[string]DeviceInfo{
				"dev1": {
					state: pluginapi.Healthy,
					nodes: []pluginapi.DeviceSpec{
						{
							HostPath:      "/dev/dev1",
							ContainerPath: "/dev/dev1",
							Permissions:   "rw",
						},
					},
					cdiSpec: &cdispec.Spec{
						Kind:    "intel.com/foo",
						Version: "0.5.0",
						Devices: []cdispec.Device{
							{
								Name: "dev2",
								ContainerEdits: cdispec.ContainerEdits{
									Hooks: []*cdispec.Hook{
										{
											HookName: "createRuntime",
											Path:     "/bin/my-hook",
										},
									},
								},
							},
						},
					},
				},
				"dev2": {
					state: pluginapi.Healthy,
					nodes: []pluginapi.DeviceSpec{
						{
							HostPath:      "/dev/dev2",
							ContainerPath: "/dev/dev2",
							Permissions:   "rw",
						},
					},
					cdiSpec: &cdispec.Spec{
						Kind:    "intel.com/bar",
						Version: "0.5.0",
						Devices: []cdispec.Device{
							{
								Name: "dev2",
								ContainerEdits: cdispec.ContainerEdits{
									Hooks: []*cdispec.Hook{
										{
											HookName: "createRuntime",
											Path:     "/bin/my-hook",
										},
									},
								},
							},
						},
					},
				},
			},
			checkCdiFiles:     []string{filepath.Join(tmpRoot, "intel.com-foo-dev1.yaml"), filepath.Join(tmpRoot, "intel.com-bar-dev2.yaml")},
			expectedAllocated: 2,
		},
		{
			name: "Allocate two healthy devices with one CDI device",
			devices: map[string]DeviceInfo{
				"dev1": {
					state: pluginapi.Healthy,
					nodes: []pluginapi.DeviceSpec{
						{
							HostPath:      "/dev/dev1",
							ContainerPath: "/dev/dev1",
							Permissions:   "rw",
						},
					},
					cdiSpec: &cdispec.Spec{
						Kind:    "intel.com/foo",
						Version: "0.5.0",
						Devices: []cdispec.Device{
							{
								Name: "dev",
								ContainerEdits: cdispec.ContainerEdits{
									Hooks: []*cdispec.Hook{
										{
											HookName: "createRuntime",
											Path:     "/bin/my-hook",
										},
									},
								},
							},
						},
					},
				},
				"dev2": {
					state: pluginapi.Healthy,
					nodes: []pluginapi.DeviceSpec{
						{
							HostPath:      "/dev/dev2",
							ContainerPath: "/dev/dev2",
							Permissions:   "rw",
						},
					},
					cdiSpec: &cdispec.Spec{
						Kind:    "intel.com/foo",
						Version: "0.5.0",
						Devices: []cdispec.Device{
							{
								Name: "dev",
								ContainerEdits: cdispec.ContainerEdits{
									Hooks: []*cdispec.Hook{
										{
											HookName: "createRuntime",
											Path:     "/bin/my-hook",
										},
									},
								},
							},
						},
					},
				},
			},
			checkCdiFiles:     []string{filepath.Join(tmpRoot, "intel.com-foo-dev.yaml")},
			expectedAllocated: 2,
		},
		{
			name: "Allocate healthy device with failing postAllocate hook",
			devices: map[string]DeviceInfo{
				"dev1": {
					state: pluginapi.Healthy,
					nodes: []pluginapi.DeviceSpec{
						{
							HostPath:      "/dev/dev1",
							ContainerPath: "/dev/dev1",
							Permissions:   "rw",
						},
					},
				},
			},
			postAllocate: func(resp *pluginapi.AllocateResponse) error {
				return fmt.Errorf("%w for %q", errFake, "dev1")
			},
			expectedErr: true,
		},
	}

	for _, tt := range tcases {
		rqt := &pluginapi.AllocateRequest{
			ContainerRequests: []*pluginapi.ContainerAllocateRequest{
				{DevicesIds: []string{"dev-1"}},
			},
		}

		if len(tt.devices) > 0 {
			devNames := []string{}
			for devName := range tt.devices {
				devNames = append(devNames, devName)
			}

			rqt.ContainerRequests[0].DevicesIds = devNames
		}

		srv.devices = tt.devices
		srv.postAllocate = tt.postAllocate
		resp, err := srv.Allocate(context.Background(), rqt)

		if tt.expectedErr && err == nil {
			t.Errorf("Test case '%s': no error returned", tt.name)
			continue
		}

		if !tt.expectedErr && err != nil {
			t.Errorf("Test case '%s': got unexpected error %+v", tt.name, err)
			continue
		}

		if tt.expectedAllocated > 0 && len(resp.ContainerResponses[0].Devices) != tt.expectedAllocated {
			t.Errorf("Test case '%s': allocated wrong number of devices", tt.name)
		}

		if tt.expectedAllocated > 1 {
			if reflect.DeepEqual(resp.ContainerResponses[0].Devices[0], resp.ContainerResponses[0].Devices[1]) {
				t.Errorf("Test case '%s': got equal dev nodes in the same response", tt.name)
			}
		}
		if len(tt.checkCdiFiles) > 0 {
			for _, cdiFile := range tt.checkCdiFiles {
				stat, err := os.Stat(cdiFile)
				if err != nil {
					t.Errorf("Test case '%s': couldn't find cdi spec for device (%s)", tt.name, cdiFile)
				}

				if stat.Mode() != 0o644 {
					t.Errorf("Test case '%s': wrong mode set for the cdi spec file (%s)", tt.name, cdiFile)
				}
			}

			if len(resp.ContainerResponses[0].CdiDevices) == 0 {
				t.Errorf("Test case '%s': no cdi devices in allocate response", tt.name)
			}
		}
	}
}

// Minimal implementation of pluginapi.DevicePlugin_ListAndWatchServer.
type listAndWatchServerStub struct {
	cdata       chan []*pluginapi.Device
	testServer  *server
	generateErr int
	sendCounter int
	ctx         context.Context
}

func (s *listAndWatchServerStub) Send(resp *pluginapi.ListAndWatchResponse) error {
	s.sendCounter = s.sendCounter + 1
	if s.generateErr == s.sendCounter {
		klog.V(4).Info("listAndWatchServerStub::Send returns error")
		return errFake
	}

	klog.V(4).Info("listAndWatchServerStub::Send", resp.Devices)
	s.cdata <- resp.Devices

	return nil
}

func (s *listAndWatchServerStub) Context() context.Context {
	if s.ctx != nil {
		return s.ctx
	}
	return context.Background()
}

func (s *listAndWatchServerStub) RecvMsg(m any) error {
	return nil
}

func (s *listAndWatchServerStub) SendMsg(m any) error {
	return nil
}

func (s *listAndWatchServerStub) SendHeader(m metadata.MD) error {
	return nil
}

func (s *listAndWatchServerStub) SetHeader(m metadata.MD) error {
	return nil
}

func (s *listAndWatchServerStub) SetTrailer(m metadata.MD) {
}

func TestListAndWatch(t *testing.T) {
	tcases := []struct {
		name        string
		updates     []map[string]DeviceInfo
		errorOnCall int
	}{
		{
			name: "No updates and close",
		},
		{
			name:        "No updates and close, but expect streaming error",
			errorOnCall: 1,
		},
		{
			name: "Send 1 update",
			updates: []map[string]DeviceInfo{
				{
					"fake_id": {
						state: pluginapi.Healthy,
						nodes: []pluginapi.DeviceSpec{
							{
								HostPath:      "/dev/fake-device.0",
								ContainerPath: "/dev/fake-device.0",
								Permissions:   "rw",
							},
						},
					},
				},
			},
		},
		{
			name: "Send 1 update, but expect streaming error",
			updates: []map[string]DeviceInfo{
				{
					"fake_id": {
						state: pluginapi.Healthy,
						nodes: []pluginapi.DeviceSpec{
							{
								HostPath:      "/dev/fake-device.0",
								ContainerPath: "/dev/fake-device.0",
								Permissions:   "rw",
							},
						},
					},
				},
			},
			errorOnCall: 2,
		},
	}

	for _, tt := range tcases {
		devCh := make(chan map[string]DeviceInfo, len(tt.updates))
		testServer := newTestServer()
		testServer.updatesCh = devCh

		server := &listAndWatchServerStub{
			testServer:  testServer,
			generateErr: tt.errorOnCall,
			cdata:       make(chan []*pluginapi.Device, len(tt.updates)+1),
		}

		// push device infos to DM's channel
		for _, update := range tt.updates {
			devCh <- update
		}

		close(devCh)

		err := testServer.ListAndWatch(&pluginapi.Empty{}, server)
		if err != nil && tt.errorOnCall == 0 {
			t.Errorf("Test case '%s': got unexpected error %+v", tt.name, err)
		}

		if err == nil && tt.errorOnCall != 0 {
			t.Errorf("Test case '%s': expected an error, but got nothing", tt.name)
		}
	}
}

func TestListAndWatchSendFailureEndsOnlyStream(t *testing.T) {
	srv := newTestServer()
	startTestGRPCServer(t, srv)

	failing := &listAndWatchServerStub{
		testServer:  srv,
		generateErr: 2,
		cdata:       make(chan []*pluginapi.Device, 2),
	}
	errCh := make(chan error, 1)
	go func() { errCh <- srv.ListAndWatch(&pluginapi.Empty{}, failing) }()

	srv.Update(map[string]DeviceInfo{"dev1": {state: pluginapi.Healthy}})

	select {
	case err := <-errCh:
		if err == nil || !strings.Contains(err.Error(), "cannot update device list") {
			t.Fatalf("ListAndWatch error = %v, want send error", err)
		}
	case <-time.After(time.Second):
		t.Fatal("ListAndWatch did not return after stream send failure")
	}

	if state := srv.getState(); state != serving {
		t.Fatalf("server state = %v, want serving", state)
	}

	next := &listAndWatchServerStub{
		testServer: srv,
		cdata:      make(chan []*pluginapi.Device, 4),
	}
	nextErrCh := make(chan error, 1)
	go func() { nextErrCh <- srv.ListAndWatch(&pluginapi.Empty{}, next) }()

	select {
	case devices := <-next.cdata:
		if len(devices) != 1 || devices[0].ID != "dev1" {
			t.Fatalf("initial devices = %v, want dev1", devices)
		}
	case <-time.After(time.Second):
		t.Fatal("replacement ListAndWatch did not send initial devices")
	}

	srv.Update(map[string]DeviceInfo{"dev2": {state: pluginapi.Unhealthy}})
	select {
	case devices := <-next.cdata:
		if len(devices) != 1 || devices[0].ID != "dev2" {
			t.Fatalf("updated devices = %v, want dev2", devices)
		}
	case <-time.After(time.Second):
		t.Fatal("replacement ListAndWatch did not receive update")
	}

	if err := srv.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	select {
	case err := <-nextErrCh:
		if err != nil {
			t.Fatalf("replacement ListAndWatch error = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("replacement ListAndWatch did not exit after Stop")
	}
}

func TestListAndWatchContextCancel(t *testing.T) {
	srv := newTestServer()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	stream := &listAndWatchServerStub{
		testServer: srv,
		cdata:      make(chan []*pluginapi.Device, 1),
		ctx:        ctx,
	}
	errCh := make(chan error, 1)
	go func() { errCh <- srv.ListAndWatch(&pluginapi.Empty{}, stream) }()

	select {
	case <-stream.cdata:
	case <-time.After(time.Second):
		t.Fatal("ListAndWatch did not send initial devices")
	}

	cancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("ListAndWatch returned %v after context cancel, want nil", err)
		}
	case <-time.After(time.Second):
		t.Fatal("ListAndWatch did not exit after context cancel")
	}
}

func TestGetDevicePluginOptions(t *testing.T) {
	srv := newTestServer()
	if _, err := srv.GetDevicePluginOptions(context.Background(), nil); err != nil {
		t.Errorf("unexpected error: %+v", err)
	}
}

func TestPreStartContainer(t *testing.T) {
	tcases := []struct {
		preStartContainer preStartContainerFunc
		name              string
		expectedError     bool
	}{
		{
			name: "success",
			preStartContainer: func(*pluginapi.PreStartContainerRequest) error {
				return nil
			},
		},
		{
			name:          "error",
			expectedError: true,
		},
	}
	for _, tc := range tcases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newTestServer()
			srv.preStartContainer = tc.preStartContainer
			_, err := srv.PreStartContainer(context.Background(), nil)
			if !tc.expectedError && err != nil {
				t.Errorf("unexpected error: %v", err)
			} else if tc.expectedError && err == nil {
				t.Error("didn't failed when expected to fail")
				return
			}
		})
	}
}

func TestGetPreferredAllocation(t *testing.T) {
	tcases := []struct {
		getPreferredAllocation getPreferredAllocationFunc
		name                   string
		expectedError          bool
	}{
		{
			name: "success",
			getPreferredAllocation: func(*pluginapi.PreferredAllocationRequest) (*pluginapi.PreferredAllocationResponse, error) {
				return nil, nil
			},
		},
		{
			name:          "error",
			expectedError: true,
		},
	}
	for _, tc := range tcases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newTestServer()
			srv.getPreferredAllocation = tc.getPreferredAllocation
			_, err := srv.GetPreferredAllocation(context.Background(), nil)
			if !tc.expectedError && err != nil {
				t.Errorf("unexpected error: %v", err)
			} else if tc.expectedError && err == nil {
				t.Error("didn't failed when expected to fail")
				return
			}
		})
	}
}

func TestNewServer(t *testing.T) {
	_ = newServer("test", nil, nil, nil, nil)
}

func TestUpdate(t *testing.T) {
	srv := newTestServer()
	srv.Update(make(map[string]DeviceInfo))
}

func TestUpdateLatestSnapshotOnly(t *testing.T) {
	srv := newTestServer()

	done := make(chan struct{})
	go func() {
		srv.Update(map[string]DeviceInfo{"first": {}})
		srv.Update(map[string]DeviceInfo{"second": {}})
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Update blocked with no ListAndWatch receiver")
	}

	select {
	case devices := <-srv.updatesCh:
		if len(devices) != 1 {
			t.Fatalf("pending devices = %v, want only latest snapshot", devices)
		}
		if _, ok := devices["second"]; !ok {
			t.Fatalf("pending devices = %v, want second", devices)
		}
	default:
		t.Fatal("expected a pending update")
	}
}

func TestConcurrentUpdateAndStop(t *testing.T) {
	srv := newTestServer()
	startTestGRPCServer(t, srv)

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 200 {
				srv.Update(map[string]DeviceInfo{"dev1": {state: pluginapi.Healthy}})
			}
		}()
	}
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = srv.Stop()
		}()
	}

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("concurrent Update/Stop did not finish")
	}
}

func maybeLogError(f func() error, message string) {
	if err := f(); err != nil {
		klog.Errorf(message+":%+v", err)
	}
}

func TestWriteCdiSpecToFilesystemUpdatesStaleSpec(t *testing.T) {
	tmpRoot := t.TempDir()

	newSpec := func(mountPath string) *cdispec.Spec {
		return &cdispec.Spec{
			Kind:    "intel.com/gpu",
			Version: CDIVersion,
			Devices: []cdispec.Device{
				{
					Name: "card0",
					ContainerEdits: cdispec.ContainerEdits{
						DeviceNodes: []*cdispec.DeviceNode{
							{HostPath: "/dev/dri/card0", Path: "/dev/dri/card0", Permissions: "rw"},
						},
						Mounts: []*cdispec.Mount{
							{HostPath: mountPath, ContainerPath: mountPath, Type: "none", Options: []string{"bind", "ro"}},
						},
					},
				},
			},
		}
	}

	specFile := filepath.Join(tmpRoot, "intel.com-gpu-card0.yaml")
	oldMount := "/dev/dri/by-path/pci-0000:04:00.0-card"
	newMount := "/dev/dri/by-path/pci-0000:00:02.0-card"

	if _, err := writeCdiSpecToFilesystem(newSpec(oldMount), tmpRoot); err != nil {
		t.Fatalf("initial spec write failed: %+v", err)
	}

	// Writing an identical spec must not rewrite the file.
	before, err := os.Stat(specFile)
	if err != nil {
		t.Fatalf("spec file missing: %+v", err)
	}

	if _, err = writeCdiSpecToFilesystem(newSpec(oldMount), tmpRoot); err != nil {
		t.Fatalf("identical spec write failed: %+v", err)
	}

	after, err := os.Stat(specFile)
	if err != nil {
		t.Fatalf("spec file missing: %+v", err)
	}

	if !os.SameFile(before, after) {
		t.Error("identical spec was unexpectedly rewritten")
	}

	beforeData, err := os.ReadFile(specFile)
	if err != nil {
		t.Fatalf("failed to read spec file: %+v", err)
	}

	afterData, err := os.ReadFile(specFile)
	if err != nil {
		t.Fatalf("failed to read spec file: %+v", err)
	}

	if strings.Compare(string(beforeData), string(afterData)) != 0 {
		t.Error("spec file was unexpectedly modified")
	}

	// Same device name with different content (e.g. card renumbered) must update the file.
	if _, err = writeCdiSpecToFilesystem(newSpec(newMount), tmpRoot); err != nil {
		t.Fatalf("updated spec write failed: %+v", err)
	}

	data, err := os.ReadFile(specFile)
	if err != nil {
		t.Fatalf("failed to read spec file: %+v", err)
	}

	if !strings.Contains(string(data), newMount) || strings.Contains(string(data), oldMount) {
		t.Errorf("stale CDI spec was not updated:\n%s", data)
	}
}
