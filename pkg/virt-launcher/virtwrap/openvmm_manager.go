/*
 * This file is part of the KubeVirt project
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 *
 * Copyright The KubeVirt Authors.
 *
 */

package virtwrap

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/goterm/term"
	k8sv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"

	backupv1 "kubevirt.io/api/backup/v1alpha1"
	v1 "kubevirt.io/api/core/v1"
	"kubevirt.io/client-go/log"

	cloudinit "kubevirt.io/kubevirt/pkg/cloud-init"
	"kubevirt.io/kubevirt/pkg/config"
	containerdisk "kubevirt.io/kubevirt/pkg/container-disk"
	ephemeraldiskutils "kubevirt.io/kubevirt/pkg/ephemeral-disk-utils"
	cmdv1 "kubevirt.io/kubevirt/pkg/handler-launcher-com/cmd/v1"
	"kubevirt.io/kubevirt/pkg/network/cache"
	netsetup "kubevirt.io/kubevirt/pkg/network/setup/launcher"
	netvmispec "kubevirt.io/kubevirt/pkg/network/vmispec"
	"kubevirt.io/kubevirt/pkg/safepath"
	"kubevirt.io/kubevirt/pkg/storage/volumepath"
	"kubevirt.io/kubevirt/pkg/unsafepath"
	cmdclient "kubevirt.io/kubevirt/pkg/virt-handler/cmd-client"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/api"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/stats"
)

const (
	openVMMBinaryPath              = "/usr/bin/openvmm"
	openVMMUEFIFirmwarePath        = "/openvmm/MSVM.fd"
	openVMMX64UEFITemplatePath     = "/openvmm/uefi-templates/x64.json"
	openVMMAArch64UEFITemplatePath = "/openvmm/uefi-templates/aarch64.json"
	openVMMConsoleDir              = "/var/run/kubevirt-private"
	openVMMStderrFile              = "openvmm.stderr.log"
	openVMMCOM2Socket              = "openvmm-com2.sock"
	// This is the address on which OpenVMM process's VNC server listens on
	openVMMVNCListenAddress = "0.0.0.0"
	// This is the address to which the VNC proxy will connect to forward VNC connections to the OpenVMM process
	vncForwarderTargetAddress = "127.0.0.1"
	openVMMVNCPort            = "5900"
	openVMMVNCSocket          = "virt-vnc"
)

type openVMMState uint8

const (
	openVMMNotStarted openVMMState = iota
	openVMMRunning
	openVMMStopped
	openVMMFailed
)

type domainEventNotifier interface {
	SendDomainEvent(event watch.Event) error
}

type openVMMDisk struct {
	disk     api.Disk
	bus      v1.DiskBus
	path     string
	readOnly bool
	dvd      bool
}

type OpenVMMDomainManager struct {
	mutex sync.RWMutex

	state       openVMMState
	command     *exec.Cmd
	domain      *api.Domain
	stopPending bool
	pidDir      string
	notifier    domainEventNotifier
	events      chan<- watch.Event

	commandFactory        func(string, ...string) *exec.Cmd
	diskPath              func(int) string
	filesystemDiskPath    func(string) string
	imageVolumeDiskPath   func(int, string) (*safepath.Path, error)
	kernelPath            func(string) string
	imageVolumeKernelPath func(string) (*safepath.Path, error)
	imageVolumeEnabled    bool
	consoleDir            string
	socketsDir            string
	guestExecLock         chan struct{}
	networkSetup          func(*v1.VirtualMachineInstance, *api.Domain, *cmdv1.VirtualMachineOptions) (string, error)
	prepareProvisioning   func(*v1.VirtualMachineInstance) error
	cloudInitIsoPath      func(cloudinit.DataSourceType, string, string) string
	sysprepDiskPath       func(string) string
	vncListener           net.Listener
	vncTargetAddress      string
	vncSocketPath         string
}

func NewOpenVMMDomainManager(pidDir string, notifier domainEventNotifier, events chan<- watch.Event, imageVolumeEnabled bool) DomainManager {
	return &OpenVMMDomainManager{
		state:                 openVMMNotStarted,
		pidDir:                pidDir,
		notifier:              notifier,
		events:                events,
		commandFactory:        exec.Command,
		diskPath:              containerdisk.GetDiskTargetPathFromLauncherView,
		filesystemDiskPath:    volumepath.Filesystem,
		imageVolumeDiskPath:   getDiskTargetPathFromImageVolumeView,
		kernelPath:            containerdisk.GetKernelBootArtifactPathFromLauncherView,
		imageVolumeKernelPath: getKernelBootArtifactPathFromImageVolumeView,
		imageVolumeEnabled:    imageVolumeEnabled,
		consoleDir:            openVMMConsoleDir,
		socketsDir:            cmdclient.SocketsDirectory(),
		guestExecLock:         make(chan struct{}, 1),
		cloudInitIsoPath:      cloudinit.GetIsoFilePath,
		sysprepDiskPath:       config.GetSysprepDiskPath,
		vncTargetAddress:      net.JoinHostPort(vncForwarderTargetAddress, openVMMVNCPort),
	}
}

func (l *OpenVMMDomainManager) SyncVMI(vmi *v1.VirtualMachineInstance, _ bool, options *cmdv1.VirtualMachineOptions) (*api.DomainSpec, error) {
	l.mutex.Lock()
	switch l.state {
	case openVMMRunning, openVMMStopped:
		spec := l.domain.Spec.DeepCopy()
		l.mutex.Unlock()
		return spec, nil
	case openVMMFailed:
		l.mutex.Unlock()
		return nil, fmt.Errorf("OpenVMM has already failed and will not be restarted")
	}

	if l.imageVolumeEnabled {
		if err := l.linkImageVolumeFilePaths(vmi); err != nil {
			l.mutex.Unlock()
			return nil, err
		}
	}
	prepareProvisioning := l.prepareProvisioning
	if prepareProvisioning == nil {
		prepareProvisioning = l.prepareProvisioningMedia
	}
	if err := prepareProvisioning(vmi); err != nil {
		l.mutex.Unlock()
		return nil, err
	}

	domain, args, err := l.buildDomainAndCommand(vmi, options)
	if err != nil {
		l.mutex.Unlock()
		return nil, err
	}

	stderrPath := filepath.Join(l.consoleDir, string(vmi.UID), openVMMStderrFile)
	stderrFile, err := os.OpenFile(stderrPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		l.mutex.Unlock()
		return nil, fmt.Errorf("failed to open OpenVMM stderr log %s: %w", stderrPath, err)
	}
	pty, err := term.OpenPTY()
	if err != nil {
		_ = stderrFile.Close()
		l.mutex.Unlock()
		return nil, fmt.Errorf("failed to create OpenVMM controlling terminal: %w", err)
	}
	if openVMMGraphicsEnabled(vmi) {
		if err := l.startVNCProxyLocked(vmi.UID); err != nil {
			_ = stderrFile.Close()
			_ = pty.Close()
			l.mutex.Unlock()
			return nil, err
		}
	}
	var serial *openVMMSerialBroker
	if openVMMSerialConsoleEnabled(vmi) {
		serial, err = newOpenVMMSerialBroker(
			filepath.Join(l.consoleDir, string(vmi.UID)),
			openVMMSerialLogEnabled(vmi, options),
			ephemeraldiskutils.DefaultOwnershipManager.UnsafeSetFileOwnership,
			func(err error) {
				log.Log.Object(vmi).Reason(err).Error("OpenVMM serial broker")
			},
			func() {
				log.Log.Object(vmi).Info("OpenVMM serial socket reconnected; capture resumes when OpenVMM accepts it, and output emitted during the gap cannot be recovered")
			},
		)
		if err != nil {
			_ = stderrFile.Close()
			_ = pty.Close()
			l.stopVNCProxyLocked()
			l.mutex.Unlock()
			return nil, err
		}
	}

	command := l.commandFactory(openVMMBinaryPath, args...)
	command.Stdin = pty.Slave
	command.Stdout = pty.Slave
	command.Stderr = stderrFile
	command.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
	// Add logging for the OpenVMM command being executed
	log.Log.Infof("Starting OpenVMM with command: %s %v; stderr: %s", openVMMBinaryPath, args, stderrPath)
	if err := command.Start(); err != nil {
		if serial != nil {
			serial.Stop()
		}
		_ = stderrFile.Close()
		_ = pty.Close()
		l.stopVNCProxyLocked()
		l.state = openVMMFailed
		l.mutex.Unlock()
		return nil, fmt.Errorf("failed to start OpenVMM: %w", err)
	}
	if err := stderrFile.Close(); err != nil {
		log.Log.Reason(err).Warningf("failed to close parent copy of OpenVMM stderr log %s", stderrPath)
	}
	if err := pty.Slave.Close(); err != nil {
		log.Log.Reason(err).Warning("failed to close parent copy of OpenVMM PTY slave")
	}
	go func() { _, _ = io.Copy(io.Discard, pty.Master) }()

	l.command = command
	l.domain = domain
	l.state = openVMMRunning
	if err := l.writePIDFileLocked(domain.Spec.Name, command.Process.Pid); err != nil {
		_ = command.Process.Kill()
		l.stopVNCProxyLocked()
		go func() {
			_ = command.Wait()
			if serial != nil {
				serial.Stop()
			}
			_ = pty.Master.Close()
		}()
		l.state = openVMMFailed
		l.mutex.Unlock()
		return nil, err
	}
	spec := domain.Spec.DeepCopy()
	event := watch.Event{Type: watch.Added, Object: domain.DeepCopy()}
	l.mutex.Unlock()

	l.publish(event)
	go l.waitForExit(command, pty.Master, serial)
	return spec, nil
}

func (l *OpenVMMDomainManager) linkImageVolumeFilePaths(vmi *v1.VirtualMachineInstance) error {
	for volumeIndex, volume := range vmi.Spec.Volumes {
		if volume.ContainerDisk == nil {
			continue
		}
		backingFile := l.diskPath(volumeIndex)
		fileToSoftLink, err := l.imageVolumeDiskPath(volumeIndex, volume.ContainerDisk.Path)
		if err != nil {
			return fmt.Errorf("failed to find disk file from ImageVolume: %v", err)
		}
		if err := os.Symlink(unsafepath.UnsafeAbsolute(fileToSoftLink.Raw()), backingFile); err != nil && !os.IsExist(err) {
			return fmt.Errorf("error creating symlink for containerDisk: %v", err)
		}
	}

	if vmi.Spec.Domain.Firmware == nil || vmi.Spec.Domain.Firmware.KernelBoot == nil || vmi.Spec.Domain.Firmware.KernelBoot.Container == nil {
		return nil
	}

	kernelBoot := vmi.Spec.Domain.Firmware.KernelBoot.Container
	if kernelBoot.KernelPath == "" {
		return nil
	}
	kernelPath := l.kernelPath(kernelBoot.KernelPath)
	if err := os.MkdirAll(filepath.Dir(kernelPath), 0755); err != nil {
		return fmt.Errorf("failed to create kernel boot artifact directory: %w", err)
	}
	fileToSoftLink, err := l.imageVolumeKernelPath(kernelBoot.KernelPath)
	if err != nil {
		return fmt.Errorf("failed to find kernel boot artifact from ImageVolume: %v", err)
	}
	if err := os.Symlink(unsafepath.UnsafeAbsolute(fileToSoftLink.Raw()), kernelPath); err != nil && !os.IsExist(err) {
		return fmt.Errorf("error creating symlink for kernel boot artifact: %v", err)
	}
	return nil
}

func (l *OpenVMMDomainManager) buildDomainAndCommand(vmi *v1.VirtualMachineInstance, options *cmdv1.VirtualMachineOptions) (*api.Domain, []string, error) {
	uefiBoot := vmi.IsBootloaderEFI()
	var kernelBoot *v1.KernelBoot
	var kernelPath string
	if !uefiBoot {
		if vmi.Spec.Domain.Firmware == nil || vmi.Spec.Domain.Firmware.KernelBoot == nil || vmi.Spec.Domain.Firmware.KernelBoot.Container == nil {
			return nil, nil, fmt.Errorf("OpenVMM requires an external kernel boot container")
		}
		kernelBoot = vmi.Spec.Domain.Firmware.KernelBoot
		if kernelBoot.Container.KernelPath == "" {
			return nil, nil, fmt.Errorf("OpenVMM requires an external kernel path")
		}
		kernelPath = l.kernelPath(kernelBoot.Container.KernelPath)
		if _, err := os.Stat(kernelPath); err != nil {
			return nil, nil, fmt.Errorf("failed to access kernel at %s: %w", kernelPath, err)
		}
	}

	disks, err := l.disks(vmi)
	if err != nil {
		return nil, nil, err
	}
	for _, disk := range disks {
		if _, err := os.Stat(disk.path); err != nil {
			return nil, nil, fmt.Errorf("failed to access disk %s at %s: %w", disk.disk.Alias.GetName(), disk.path, err)
		}
	}

	topology, processorCount := openVMMCPUTopology(vmi)
	memoryMiB := openVMMMemoryMiB(vmi)

	domain := &api.Domain{
		ObjectMeta: metav1.ObjectMeta{Name: vmi.Name, Namespace: vmi.Namespace, UID: vmi.UID},
		Spec: api.DomainSpec{
			Type:   "openvmm",
			Name:   api.VMINamespaceKeyFunc(vmi),
			UUID:   string(vmi.UID),
			OS:     api.OS{Kernel: kernelPath},
			Memory: api.Memory{Value: uint64(memoryMiB), Unit: "MiB"},
			VCPU:   &api.VCPU{CPUs: uint32(processorCount)},
			CPU:    api.CPU{Topology: topology},
			Metadata: api.Metadata{KubeVirt: api.KubeVirtMetadata{
				UID: vmi.UID,
			}},
			Devices: api.Devices{},
		},
	}
	for _, disk := range disks {
		domain.Spec.Devices.Disks = append(domain.Spec.Devices.Disks, disk.disk)
	}
	if uefiBoot {
		domain.Spec.OS.BootLoader = &api.Loader{Path: openVMMUEFIFirmwarePath}
	} else {
		domain.Spec.OS.KernelArgs = kernelBoot.KernelArgs
	}
	domain.SetState(api.Running, api.ReasonUnknown)

	consolePath := filepath.Join(l.consoleDir, string(vmi.UID), openVMMSerialSocket)
	if err := os.MkdirAll(filepath.Dir(consolePath), 0755); err != nil {
		return nil, nil, fmt.Errorf("failed to create OpenVMM console directory: %w", err)
	}
	com2Path := filepath.Join(l.socketsDir, openVMMCOM2Socket)
	if err := os.MkdirAll(l.socketsDir, 0755); err != nil {
		return nil, nil, fmt.Errorf("failed to create OpenVMM socket directory: %w", err)
	}

	args := []string{}
	if uefiBoot {
		args = append(args, "--uefi", "--uefi-firmware", openVMMUEFIFirmwarePath)
		secureBoot := vmi.Spec.Domain.Firmware.Bootloader.EFI.SecureBoot
		if secureBoot == nil || *secureBoot {
			var templatePath string
			switch vmi.Spec.Architecture {
			case "amd64":
				templatePath = openVMMX64UEFITemplatePath
			case "arm64":
				templatePath = openVMMAArch64UEFITemplatePath
			default:
				return nil, nil, fmt.Errorf("OpenVMM secure boot does not support architecture %q", vmi.Spec.Architecture)
			}
			args = append(args, "--secure-boot", "--custom-uefi-json", templatePath)
		}
	} else {
		args = append(args, "--kernel", kernelPath)
	}
	args = append(args,
		"--processors", strconv.FormatUint(uint64(processorCount), 10),
		"--memory", fmt.Sprintf("%dM", memoryMiB),
	)
	if openVMMGraphicsEnabled(vmi) {
		args = append(args,
			"--vnc-listen", openVMMVNCListenAddress,
			"--vnc-port", openVMMVNCPort,
			"--gfx",
		)
	}
	hasVMBusDisks := false
	hasVirtioDisks := false
	for _, disk := range disks {
		hasVMBusDisks = hasVMBusDisks || disk.bus == v1.DiskBusVMBus
		hasVirtioDisks = hasVirtioDisks || disk.bus == v1.DiskBusVirtio
	}
	if hasVMBusDisks {
		args = append(args, "--vmbus-scsi", "id=scsi0")
	}
	if hasVirtioDisks {
		args = append(args, "--pcie-root-complex", "rc0")
	}
	for index, disk := range disks {
		diskSpec := "file:" + disk.path
		if disk.readOnly {
			diskSpec += ",ro"
		}
		switch disk.bus {
		case v1.DiskBusVMBus:
			if disk.dvd {
				diskSpec += ",dvd"
			}
			args = append(args, "--disk", diskSpec+",on=scsi0")
		case v1.DiskBusVirtio:
			if disk.dvd {
				return nil, nil, fmt.Errorf("OpenVMM does not support cdrom device %s on virtio-blk", disk.disk.Alias.GetName())
			}
			port := fmt.Sprintf("disk%d", index)
			args = append(args,
				"--pcie-root-port", "rc0:"+port,
				"--virtio-blk", diskSpec+",pcie_port="+port,
			)
		}
	}
	if !uefiBoot && kernelBoot.KernelArgs != "" {
		args = append(args, "-c", kernelBoot.KernelArgs)
	}

	if len(vmi.Spec.Domain.Devices.Interfaces) > 0 {
		setupNetwork := l.networkSetup
		if setupNetwork == nil {
			setupNetwork = l.setupNetwork
		}
		tapName, err := setupNetwork(vmi, domain, options)
		if err != nil {
			return nil, nil, err
		}
		networkBackend, err := openVMMNetworkBackend(domain, tapName)
		if err != nil {
			return nil, nil, err
		}
		if vmi.Spec.Domain.Devices.Interfaces[0].Model == v1.VMBus {
			args = append(args, "--net", networkBackend)
		} else {
			if !hasVirtioDisks {
				args = append(args, "--pcie-root-complex", "rc0")
			}
			args = append(args,
				"--pcie-root-port", "rc0:net0",
				"--virtio-net", "pcie_port=net0:"+networkBackend,
			)
		}
	}
	args = append(args, "--com1", "listen="+consolePath)
	args = append(args, "--com2", "listen="+com2Path)

	return domain, args, nil
}

func (l *OpenVMMDomainManager) prepareProvisioningMedia(vmi *v1.VirtualMachineInstance) error {
	cloudInitData, err := cloudinit.ReadCloudInitVolumeDataSource(vmi, config.SecretSourceDir)
	if err != nil {
		return fmt.Errorf("reading cloud-init volume data failed: %w", err)
	}
	if cloudInitData != nil {
		if err := cloudinit.PrepareLocalPath(vmi.Name, vmi.Namespace); err != nil {
			return fmt.Errorf("preparing cloud-init path failed: %w", err)
		}
		instanceType := vmi.Annotations[v1.ClusterInstancetypeAnnotation]
		if instanceType == "" {
			instanceType = vmi.Annotations[v1.InstancetypeAnnotation]
		}
		if err := cloudinit.GenerateLocalData(vmi, instanceType, cloudInitData); err != nil {
			return fmt.Errorf("generating cloud-init data failed: %w", err)
		}
	}
	if err := config.CreateSysprepDisks(vmi, false); err != nil {
		return fmt.Errorf("creating sysprep disks failed: %w", err)
	}
	return nil
}

func openVMMNetworkBackend(domain *api.Domain, tapName string) (string, error) {
	if len(domain.Spec.Devices.Interfaces) != 1 || domain.Spec.Devices.Interfaces[0].MAC == nil {
		return "", fmt.Errorf("network phase 2 did not provide a MAC address")
	}
	mac, err := net.ParseMAC(domain.Spec.Devices.Interfaces[0].MAC.MAC)
	if err != nil {
		return "", fmt.Errorf("network phase 2 provided an invalid MAC address: %w", err)
	}
	openVMMMAC := strings.ToUpper(strings.ReplaceAll(mac.String(), ":", "-"))
	return fmt.Sprintf("mac=%s:tap:%s", openVMMMAC, tapName), nil
}

func openVMMGraphicsEnabled(vmi *v1.VirtualMachineInstance) bool {
	return vmi.Spec.Domain.Devices.AutoattachGraphicsDevice == nil || *vmi.Spec.Domain.Devices.AutoattachGraphicsDevice
}

func (l *OpenVMMDomainManager) startVNCProxyLocked(uid types.UID) error {
	socketPath := filepath.Join(l.consoleDir, string(uid), openVMMVNCSocket)
	if err := os.Remove(socketPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("failed to remove stale OpenVMM VNC socket: %w", err)
	}
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		return fmt.Errorf("failed to listen on OpenVMM VNC socket %s: %w", socketPath, err)
	}
	l.vncListener = listener
	l.vncSocketPath = socketPath
	go l.serveVNCProxy(listener)
	return nil
}

func (l *OpenVMMDomainManager) serveVNCProxy(listener net.Listener) {
	for {
		client, err := listener.Accept()
		if err != nil {
			if !errors.Is(err, net.ErrClosed) {
				log.Log.Reason(err).Error("OpenVMM VNC proxy failed to accept a connection")
			}
			return
		}
		go l.proxyVNCConnection(client)
	}
}

func (l *OpenVMMDomainManager) proxyVNCConnection(client net.Conn) {
	defer client.Close()
	server, err := dialOpenVMMVNC(l.vncTargetAddress)
	if err != nil {
		log.Log.Reason(err).Errorf("OpenVMM VNC proxy failed to connect to %s", l.vncTargetAddress)
		return
	}
	defer server.Close()

	done := make(chan struct{}, 2)
	go func() {
		_, _ = io.Copy(server, client)
		done <- struct{}{}
	}()
	go func() {
		_, _ = io.Copy(client, server)
		done <- struct{}{}
	}()
	<-done
}

func dialOpenVMMVNC(address string) (net.Conn, error) {
	deadline := time.Now().Add(5 * time.Second)
	for {
		conn, err := net.DialTimeout("tcp", address, 250*time.Millisecond)
		if err == nil {
			return conn, nil
		}
		if time.Now().After(deadline) {
			return nil, err
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (l *OpenVMMDomainManager) stopVNCProxyLocked() {
	if l.vncListener != nil {
		_ = l.vncListener.Close()
		l.vncListener = nil
	}
	if l.vncSocketPath != "" {
		if err := os.Remove(l.vncSocketPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Log.Reason(err).Warning("failed to remove OpenVMM VNC socket")
		}
		l.vncSocketPath = ""
	}
}

func openVMMCPUTopology(vmi *v1.VirtualMachineInstance) (*api.CPUTopology, uint32) {
	topology := &api.CPUTopology{Sockets: 1, Cores: 1, Threads: 1}
	if cpu := vmi.Spec.Domain.CPU; cpu != nil {
		if cpu.Sockets > 0 {
			topology.Sockets = cpu.Sockets
		}
		if cpu.Cores > 0 {
			topology.Cores = cpu.Cores
		}
		if cpu.Threads > 0 {
			topology.Threads = cpu.Threads
		}
		if cpu.Sockets > 0 || cpu.Cores > 0 || cpu.Threads > 0 {
			return topology, topology.Sockets * topology.Cores * topology.Threads
		}
	}

	if cpu, exists := vmi.Spec.Domain.Resources.Limits[k8sv1.ResourceCPU]; exists && cpu.Value() > 0 {
		topology.Sockets = uint32(cpu.Value())
	} else if cpu, exists := vmi.Spec.Domain.Resources.Requests[k8sv1.ResourceCPU]; exists && cpu.Value() > 0 {
		topology.Sockets = uint32(cpu.Value())
	}
	return topology, topology.Sockets
}

func openVMMMemoryMiB(vmi *v1.VirtualMachineInstance) int64 {
	const (
		mib                = int64(1024 * 1024)
		defaultMemoryBytes = int64(1024 * 1024 * 1024)
	)

	memoryBytes := defaultMemoryBytes
	if vmi.Spec.Domain.Memory != nil && vmi.Spec.Domain.Memory.Guest != nil {
		memoryBytes = vmi.Spec.Domain.Memory.Guest.Value()
	} else if memory, exists := vmi.Spec.Domain.Resources.Requests[k8sv1.ResourceMemory]; exists {
		memoryBytes = memory.Value()
	} else if memory, exists := vmi.Spec.Domain.Resources.Limits[k8sv1.ResourceMemory]; exists {
		memoryBytes = memory.Value()
	}
	if memoryBytes <= 0 {
		memoryBytes = defaultMemoryBytes
	}
	return max(int64(1), (memoryBytes+mib-1)/mib)
}

func (l *OpenVMMDomainManager) disks(vmi *v1.VirtualMachineInstance) ([]openVMMDisk, error) {
	if len(vmi.Spec.Domain.Devices.Disks) == 0 {
		return nil, fmt.Errorf("OpenVMM PoC requires at least one disk")
	}
	volumes := make(map[string]struct {
		volume v1.Volume
		index  int
	}, len(vmi.Spec.Volumes))
	for index, volume := range vmi.Spec.Volumes {
		volumes[volume.Name] = struct {
			volume v1.Volume
			index  int
		}{volume: volume, index: index}
	}

	resolved := make([]openVMMDisk, 0, len(vmi.Spec.Domain.Devices.Disks))
	for _, diskDevice := range vmi.Spec.Domain.Devices.Disks {
		volumeEntry, exists := volumes[diskDevice.Name]
		if !exists {
			return nil, fmt.Errorf("no matching volume with name %s found", diskDevice.Name)
		}
		volume := volumeEntry.volume
		bus := v1.DiskBusVirtio
		device := "disk"
		readOnly := false
		dvd := false
		switch {
		case diskDevice.Disk != nil:
			if diskDevice.Disk.Bus != "" {
				bus = diskDevice.Disk.Bus
			}
			readOnly = diskDevice.Disk.ReadOnly
		case diskDevice.CDRom != nil:
			device = "cdrom"
			dvd = true
			readOnly = true
			if diskDevice.CDRom.Bus != "" {
				bus = diskDevice.CDRom.Bus
			}
		default:
			return nil, fmt.Errorf("OpenVMM PoC disk %s must be a disk or cdrom device", diskDevice.Name)
		}
		if bus != v1.DiskBusVirtio && bus != v1.DiskBusVMBus {
			return nil, fmt.Errorf("OpenVMM PoC disk %s bus must be virtio or vmbus", diskDevice.Name)
		}

		var diskPath string
		switch {
		case volume.ContainerDisk != nil:
			diskPath = l.diskPath(volumeEntry.index)
			readOnly = true
		case volume.PersistentVolumeClaim != nil:
			diskPath = l.filesystemDiskPath(volume.Name)
		case volume.HostDisk != nil && isPVCBacked(volume.Name, vmi):
			diskPath = volume.HostDisk.Path
		case volume.CloudInitNoCloud != nil:
			diskPath = l.cloudInitIsoPath(cloudinit.DataSourceNoCloud, vmi.Name, vmi.Namespace)
			readOnly = true
		case volume.CloudInitConfigDrive != nil:
			diskPath = l.cloudInitIsoPath(cloudinit.DataSourceConfigDrive, vmi.Name, vmi.Namespace)
			readOnly = true
		case volume.Sysprep != nil:
			diskPath = l.sysprepDiskPath(volume.Name)
			readOnly = true
		default:
			return nil, fmt.Errorf("OpenVMM PoC disk %s has an unsupported volume source", diskDevice.Name)
		}
		apiDisk := api.Disk{
			Device: device,
			Type:   "file",
			Source: api.DiskSource{File: diskPath},
			Target: api.DiskTarget{Bus: bus},
			Alias:  api.NewUserDefinedAlias(diskDevice.Name),
		}
		if readOnly {
			apiDisk.ReadOnly = &api.ReadOnly{}
		}
		resolved = append(resolved, openVMMDisk{disk: apiDisk, bus: bus, path: diskPath, readOnly: readOnly, dvd: dvd})
	}
	return resolved, nil
}

func (l *OpenVMMDomainManager) setupNetwork(vmi *v1.VirtualMachineInstance, domain *api.Domain, options *cmdv1.VirtualMachineOptions) (string, error) {
	if len(vmi.Spec.Domain.Devices.Interfaces) != 1 || len(vmi.Spec.Networks) != 1 {
		return "", fmt.Errorf("OpenVMM PoC supports at most one network interface")
	}
	iface := vmi.Spec.Domain.Devices.Interfaces[0]
	if iface.Bridge == nil && iface.Masquerade == nil {
		return "", fmt.Errorf("OpenVMM PoC network interface must use bridge or masquerade binding")
	}
	domain.Spec.Devices.Interfaces = []api.Interface{{
		Type:  "ethernet",
		Alias: api.NewUserDefinedAlias(iface.Name),
		Model: &api.Model{Type: v1.VirtIO},
	}}
	domainAttachments := map[string]string{iface.Name: string(v1.Tap)}
	if options != nil && options.GetInterfaceDomainAttachment()[iface.Name] != "" {
		domainAttachments = options.GetInterfaceDomainAttachment()
	}
	nonAbsentIfaces := netvmispec.FilterInterfacesSpec(vmi.Spec.Domain.Devices.Interfaces, func(iface v1.Interface) bool {
		return iface.State != v1.InterfaceStateAbsent
	})
	networks := netvmispec.FilterNetworksByInterfaces(vmi.Spec.Networks, nonAbsentIfaces)
	if err := netsetup.NewVMNetworkConfigurator(vmi, cache.CacheCreator{}, netsetup.WithDomainAttachments(domainAttachments)).SetupPodNetworkPhase2(domain, networks); err != nil {
		return "", fmt.Errorf("failed to prepare OpenVMM TAP interface: %w", err)
	}
	if domain.Spec.Devices.Interfaces[0].Target == nil || domain.Spec.Devices.Interfaces[0].Target.Device == "" {
		return "", fmt.Errorf("network phase 2 did not provide a TAP device")
	}
	return domain.Spec.Devices.Interfaces[0].Target.Device, nil
}

func (l *OpenVMMDomainManager) writePIDFileLocked(domainName string, pid int) error {
	if err := os.MkdirAll(l.pidDir, 0755); err != nil {
		return fmt.Errorf("failed to create OpenVMM PID directory: %w", err)
	}
	if err := os.WriteFile(filepath.Join(l.pidDir, domainName+".pid"), []byte(strconv.Itoa(pid)), 0644); err != nil {
		return fmt.Errorf("failed to write OpenVMM PID file: %w", err)
	}
	return nil
}

func openVMMSerialConsoleEnabled(vmi *v1.VirtualMachineInstance) bool {
	return vmi.Spec.Domain.Devices.AutoattachSerialConsole == nil || *vmi.Spec.Domain.Devices.AutoattachSerialConsole
}

func openVMMSerialLogEnabled(vmi *v1.VirtualMachineInstance, options *cmdv1.VirtualMachineOptions) bool {
	if !openVMMSerialConsoleEnabled(vmi) {
		return false
	}
	return isSerialConsoleLogEnabled(options.GetClusterConfig().GetSerialConsoleLogDisabled(), vmi)
}

func (l *OpenVMMDomainManager) waitForExit(command *exec.Cmd, ptyMaster *os.File, serial *openVMMSerialBroker) {
	err := command.Wait()
	if serial != nil {
		serial.Stop()
	}
	if err := ptyMaster.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
		log.Log.Reason(err).Warning("failed to close OpenVMM PTY master")
	}

	l.mutex.Lock()
	if command != l.command || l.state == openVMMStopped {
		l.mutex.Unlock()
		return
	}
	reason := api.ReasonShutdown
	l.state = openVMMStopped
	if err != nil && !l.stopPending {
		// Log the reason for the failure
		stderrPath := filepath.Join(l.consoleDir, string(l.domain.UID), openVMMStderrFile)
		log.Log.Reason(err).Errorf("OpenVMM process exited with an error; inspect stderr at %s", stderrPath)
		l.state = openVMMFailed
		reason = api.ReasonCrashed
	}
	l.domain.SetState(api.Shutoff, reason)
	l.stopVNCProxyLocked()
	now := metav1.Now()
	l.domain.DeletionTimestamp = &now
	event := watch.Event{Type: watch.Modified, Object: l.domain.DeepCopy()}
	pidFile := filepath.Join(l.pidDir, l.domain.Spec.Name+".pid")
	l.mutex.Unlock()

	if removeErr := os.Remove(pidFile); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
		log.Log.Reason(removeErr).Warning("failed to remove OpenVMM PID file")
	}
	l.publish(event)
}

func (l *OpenVMMDomainManager) publish(event watch.Event) {
	if l.events != nil {
		select {
		case l.events <- event:
		default:
			log.Log.Warning("dropping local OpenVMM domain event because the channel is full")
		}
	}
	if l.notifier != nil {
		if err := l.notifier.SendDomainEvent(event); err != nil {
			log.Log.Reason(err).Error("failed to publish OpenVMM domain event")
		}
	}
}

func (l *OpenVMMDomainManager) ListAllDomains() ([]*api.Domain, error) {
	l.mutex.RLock()
	defer l.mutex.RUnlock()
	if l.domain == nil {
		return nil, nil
	}
	return []*api.Domain{l.domain.DeepCopy()}, nil
}

func (l *OpenVMMDomainManager) KillVMI(_ *v1.VirtualMachineInstance) error {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	if l.command == nil || l.command.Process == nil || l.state != openVMMRunning {
		return nil
	}
	l.stopPending = true
	if err := l.command.Process.Signal(syscall.SIGTERM); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return fmt.Errorf("failed to terminate OpenVMM: %w", err)
	}
	return nil
}

func (l *OpenVMMDomainManager) DeleteVMI(vmi *v1.VirtualMachineInstance) error {
	return l.KillVMI(vmi)
}

func (l *OpenVMMDomainManager) SignalShutdownVMI(vmi *v1.VirtualMachineInstance) error {
	return l.KillVMI(vmi)
}

func (l *OpenVMMDomainManager) PauseVMI(*v1.VirtualMachineInstance) error         { return nil }
func (l *OpenVMMDomainManager) UnpauseVMI(*v1.VirtualMachineInstance) error       { return nil }
func (l *OpenVMMDomainManager) FreezeVMI(*v1.VirtualMachineInstance, int32) error { return nil }
func (l *OpenVMMDomainManager) UnfreezeVMI(*v1.VirtualMachineInstance) error      { return nil }
func (l *OpenVMMDomainManager) ResetVMI(*v1.VirtualMachineInstance) error         { return nil }
func (l *OpenVMMDomainManager) SoftRebootVMI(*v1.VirtualMachineInstance) error    { return nil }
func (l *OpenVMMDomainManager) MarkGracefulShutdownVMI()                          {}
func (l *OpenVMMDomainManager) MigrateVMI(*v1.VirtualMachineInstance, *cmdclient.MigrationOptions) error {
	return nil
}
func (l *OpenVMMDomainManager) PrepareMigrationTarget(*v1.VirtualMachineInstance, bool, *cmdv1.VirtualMachineOptions) error {
	return nil
}
func (l *OpenVMMDomainManager) CancelVMIMigration(*v1.VirtualMachineInstance) {}
func (l *OpenVMMDomainManager) FinalizeVirtualMachineMigration(*v1.VirtualMachineInstance, *cmdv1.VirtualMachineOptions) error {
	return nil
}
func (l *OpenVMMDomainManager) HotplugHostDevices(*v1.VirtualMachineInstance) error { return nil }
func (l *OpenVMMDomainManager) GuestPing(string) error                              { return nil }
func (l *OpenVMMDomainManager) MemoryDump(*v1.VirtualMachineInstance, string) error { return nil }
func (l *OpenVMMDomainManager) BackupVirtualMachine(*v1.VirtualMachineInstance, *backupv1.BackupOptions) error {
	return nil
}
func (l *OpenVMMDomainManager) RedefineCheckpoint(*v1.VirtualMachineInstance, *backupv1.BackupCheckpoint) (bool, error) {
	return false, nil
}
func (l *OpenVMMDomainManager) UpdateVCPUs(*v1.VirtualMachineInstance, *cmdv1.VirtualMachineOptions) error {
	return nil
}
func (l *OpenVMMDomainManager) UpdateGuestMemory(*v1.VirtualMachineInstance) error { return nil }
func (l *OpenVMMDomainManager) InjectLaunchSecret(*v1.VirtualMachineInstance, *v1.SEVSecretOptions) error {
	return nil
}
func (l *OpenVMMDomainManager) InterfacesStatus() []api.InterfaceStatus { return nil }
func (l *OpenVMMDomainManager) GetGuestInfo() v1.VirtualMachineInstanceGuestAgentInfo {
	return v1.VirtualMachineInstanceGuestAgentInfo{}
}
func (l *OpenVMMDomainManager) GetUsers() []v1.VirtualMachineInstanceGuestOSUser      { return nil }
func (l *OpenVMMDomainManager) GetFilesystems() []v1.VirtualMachineInstanceFileSystem { return nil }
func (l *OpenVMMDomainManager) GetGuestOSInfo() *api.GuestOSInfo                      { return nil }
func (l *OpenVMMDomainManager) GetQemuVersion() (string, error)                       { return "openvmm", nil }
func (l *OpenVMMDomainManager) GetSEVInfo() (*v1.SEVPlatformInfo, error)              { return nil, nil }
func (l *OpenVMMDomainManager) GetLaunchMeasurement(*v1.VirtualMachineInstance) (*v1.SEVMeasurementInfo, error) {
	return nil, nil
}
func (l *OpenVMMDomainManager) GetScreenshot(*v1.VirtualMachineInstance) (*cmdv1.ScreenshotResponse, error) {
	return nil, nil
}
func (l *OpenVMMDomainManager) GetGuestAgentVersion() string        { return "" }
func (l *OpenVMMDomainManager) GetAgentData(string) (string, error) { return "", nil }

func (l *OpenVMMDomainManager) GetDomainStats() (*stats.DomainStats, error) {
	l.mutex.RLock()
	defer l.mutex.RUnlock()
	result := &stats.DomainStats{}
	if l.domain != nil {
		result.Name = l.domain.Spec.Name
		result.UUID = l.domain.Spec.UUID
	}
	return result, nil
}

func (l *OpenVMMDomainManager) GetDomainDirtyRateStats(time.Duration) (*stats.DomainStatsDirtyRate, error) {
	return nil, nil
}

var _ DomainManager = (*OpenVMMDomainManager)(nil)
