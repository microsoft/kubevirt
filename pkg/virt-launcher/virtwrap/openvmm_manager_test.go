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
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	k8sv1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/types"

	v1 "kubevirt.io/api/core/v1"

	cloudinit "kubevirt.io/kubevirt/pkg/cloud-init"
	cmdv1 "kubevirt.io/kubevirt/pkg/handler-launcher-com/cmd/v1"
	hostdisk "kubevirt.io/kubevirt/pkg/host-disk"
	"kubevirt.io/kubevirt/pkg/libvmi"
	"kubevirt.io/kubevirt/pkg/pointer"
	"kubevirt.io/kubevirt/pkg/safepath"
	"kubevirt.io/kubevirt/pkg/storage/volumepath"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/agent"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/api"
)

var _ = Describe("OpenVMM manager", func() {
	newVMI := func() *v1.VirtualMachineInstance {
		vmi := libvmi.New(
			libvmi.WithContainerDisk("root", "example.invalid/root:latest"),
			libvmi.WithCPUCount(2, 1, 1),
			libvmi.WithMemoryRequest("512Mi"),
			libvmi.WithKernelBoot("example.invalid/kernel:latest", "/boot/vmlinuz", "", "root=/dev/vda1 console=ttyS0"),
		)
		vmi.Name = "testvmi"
		vmi.Namespace = "testnamespace"
		vmi.UID = types.UID("test-uid")
		return vmi
	}
	newPVCVMI := func() *v1.VirtualMachineInstance {
		vmi := newVMI()
		vmi.Spec.Volumes[0].VolumeSource = v1.VolumeSource{
			PersistentVolumeClaim: &v1.PersistentVolumeClaimVolumeSource{
				PersistentVolumeClaimVolumeSource: k8sv1.PersistentVolumeClaimVolumeSource{ClaimName: "root-pvc"},
			},
		}
		return vmi
	}

	newManager := func(tempDir string) (*OpenVMMDomainManager, string) {
		diskPath := filepath.Join(tempDir, "disk.raw")
		Expect(os.WriteFile(diskPath, []byte("disk"), 0600)).To(Succeed())
		kernelPath := filepath.Join(tempDir, "kernel-boot", "vmlinuz")
		Expect(os.MkdirAll(filepath.Dir(kernelPath), 0755)).To(Succeed())
		Expect(os.WriteFile(kernelPath, []byte("kernel"), 0600)).To(Succeed())
		manager := NewOpenVMMDomainManager(filepath.Join(tempDir, "pids"), nil, nil, false).(*OpenVMMDomainManager)
		manager.diskPath = func(int) string { return diskPath }
		manager.kernelPath = func(string) string { return kernelPath }
		manager.consoleDir = filepath.Join(tempDir, "console")
		manager.socketsDir = filepath.Join(tempDir, "sockets")
		return manager, diskPath
	}

	It("builds the basic OpenVMM command without invoking the converter", func() {
		tempDir := GinkgoT().TempDir()
		manager, diskPath := newManager(tempDir)

		domain, args, err := manager.buildDomainAndCommand(newVMI(), nil)
		Expect(err).ToNot(HaveOccurred())
		Expect(domain.Spec.UUID).To(Equal("test-uid"))
		Expect(domain.Spec.OS.Kernel).To(Equal(manager.kernelPath("/boot/vmlinuz")))
		Expect(domain.Spec.OS.KernelArgs).To(Equal("root=/dev/vda1 console=ttyS0"))
		Expect(args).To(ContainElements(
			"--pcie-root-complex", "rc0",
			"--pcie-root-port", "rc0:disk0",
			"--virtio-blk", "file:"+diskPath+",ro,pcie_port=disk0",
		))
		Expect(args).To(ContainElement("listen=" + filepath.Join(manager.consoleDir, "test-uid", openVMMSerialSocket)))
		Expect(domain.Spec.Devices.Disks[0].ReadOnly).ToNot(BeNil())
	})

	DescribeTable("applies the serial logging policy",
		func(autoattach, logging *bool, clusterDisabled, expected bool) {
			vmi := newVMI()
			vmi.Spec.Domain.Devices.AutoattachSerialConsole = autoattach
			vmi.Spec.Domain.Devices.LogSerialConsole = logging
			options := &cmdv1.VirtualMachineOptions{ClusterConfig: &cmdv1.ClusterConfig{
				SerialConsoleLogDisabled: clusterDisabled,
			}}
			Expect(openVMMSerialLogEnabled(vmi, options)).To(Equal(expected))
		},
		Entry("defaults enabled", nil, nil, false, true),
		Entry("cluster default disabled", nil, nil, true, false),
		Entry("explicit logging overrides cluster disable", nil, pointer.P(true), true, true),
		Entry("explicit logging disable overrides cluster enable", nil, pointer.P(false), false, false),
		Entry("explicit logging disable with cluster disabled", nil, pointer.P(false), true, false),
		Entry("explicit logging enabled with cluster enabled", nil, pointer.P(true), false, true),
		Entry("autoattach enabled with cluster default enabled", pointer.P(true), nil, false, true),
		Entry("autoattach enabled with cluster default disabled", pointer.P(true), nil, true, false),
		Entry("autoattach disabled overrides explicit logging", pointer.P(false), pointer.P(true), false, false),
		Entry("autoattach disabled with cluster disabled", pointer.P(false), nil, true, false),
		Entry("autoattach disabled with default logging", pointer.P(false), nil, false, false),
		Entry("autoattach enabled with explicit logging disabled", pointer.P(true), pointer.P(false), false, false),
	)

	It("uses the default logging policy without launcher options", func() {
		Expect(openVMMSerialLogEnabled(newVMI(), nil)).To(BeTrue())
	})

	DescribeTable("always configures COM2 to listen on a UNIX socket",
		func(uefiBoot, serialConsoleEnabled bool) {
			manager, _ := newManager(GinkgoT().TempDir())
			vmi := newVMI()
			if uefiBoot {
				vmi.Spec.Domain.Firmware = &v1.Firmware{
					Bootloader: &v1.Bootloader{EFI: &v1.EFI{SecureBoot: pointer.P(false)}},
				}
			}
			vmi.Spec.Domain.Devices.AutoattachSerialConsole = pointer.P(serialConsoleEnabled)
			vmi.Spec.Domain.Devices.LogSerialConsole = pointer.P(false)
			vmi.Spec.Domain.Devices.AutoattachGraphicsDevice = pointer.P(false)
			options := &cmdv1.VirtualMachineOptions{ClusterConfig: &cmdv1.ClusterConfig{
				SerialConsoleLogDisabled: true,
			}}

			_, args, err := manager.buildDomainAndCommand(vmi, options)
			Expect(err).ToNot(HaveOccurred())
			Expect(args[len(args)-4:]).To(Equal([]string{
				"--com1", "listen=" + filepath.Join(manager.consoleDir, "test-uid", openVMMSerialSocket),
				"--com2", "listen=" + filepath.Join(manager.socketsDir, openVMMCOM2Socket),
			}))
			info, err := os.Stat(manager.socketsDir)
			Expect(err).ToNot(HaveOccurred())
			Expect(info.IsDir()).To(BeTrue())
		},
		Entry("kernel boot with serial console enabled", false, true),
		Entry("kernel boot with serial console disabled", false, false),
		Entry("UEFI boot with serial console enabled", true, true),
		Entry("UEFI boot with serial console disabled", true, false),
	)

	It("reports failure to create the COM2 socket directory", func() {
		manager, diskPath := newManager(GinkgoT().TempDir())
		manager.socketsDir = filepath.Join(diskPath, "sockets")

		_, _, err := manager.buildDomainAndCommand(newVMI(), nil)
		Expect(err).To(MatchError(ContainSubstring("failed to create OpenVMM socket directory")))
	})

	It("rolls back the serial broker when OpenVMM cannot start", func() {
		manager, _ := newManager(GinkgoT().TempDir())
		manager.commandFactory = func(string, ...string) *exec.Cmd {
			return exec.Command("/nonexistent-openvmm-test-binary")
		}
		_, err := manager.SyncVMI(newVMI(), false, nil)
		Expect(err).To(MatchError(ContainSubstring("failed to start OpenVMM")))
		_, err = os.Stat(filepath.Join(manager.consoleDir, "test-uid", "virt-serial0"))
		Expect(os.IsNotExist(err)).To(BeTrue())
	})

	It("cleans up serial workers after PID-file rollback", func() {
		directory := GinkgoT().TempDir()
		manager, _ := newManager(directory)
		manager.pidDir = filepath.Join(directory, "not-a-directory")
		Expect(os.WriteFile(manager.pidDir, []byte("block"), 0600)).To(Succeed())
		manager.commandFactory = func(string, ...string) *exec.Cmd {
			return exec.Command("/bin/sleep", "30")
		}
		_, err := manager.SyncVMI(newVMI(), false, nil)
		Expect(err).To(MatchError(ContainSubstring("failed to create OpenVMM PID directory")))
		Eventually(func() bool {
			_, err := os.Stat(filepath.Join(manager.consoleDir, "test-uid", "virt-serial0"))
			return os.IsNotExist(err)
		}).Should(BeTrue())
	})

	It("resolves filesystem PVCs through the canonical KubeVirt disk path", func() {
		manager := NewOpenVMMDomainManager("", nil, nil, false).(*OpenVMMDomainManager)

		disks, err := manager.disks(newPVCVMI())
		Expect(err).ToNot(HaveOccurred())
		Expect(disks).To(HaveLen(1))
		Expect(disks[0].disk.Alias.GetName()).To(Equal("root"))
		Expect(disks[0].path).To(Equal(volumepath.Filesystem("root")))
	})

	It("resolves a filesystem PVC after virt-handler replaces it with a HostDisk", func() {
		manager := NewOpenVMMDomainManager("", nil, nil, false).(*OpenVMMDomainManager)
		vmi := newPVCVMI()
		storage := resource.MustParse("1Gi")
		volumeMode := k8sv1.PersistentVolumeFilesystem
		vmi.Status.VolumeStatus = []v1.VolumeStatus{{
			Name: "root",
			PersistentVolumeClaimInfo: &v1.PersistentVolumeClaimInfo{
				VolumeMode: &volumeMode,
				Capacity:   k8sv1.ResourceList{k8sv1.ResourceStorage: storage},
				Requests:   k8sv1.ResourceList{k8sv1.ResourceStorage: storage},
			},
		}}
		Expect(hostdisk.ReplacePVCByHostDisk(vmi)).To(Succeed())
		Expect(vmi.Spec.Volumes[0].PersistentVolumeClaim).To(BeNil())
		Expect(vmi.Spec.Volumes[0].HostDisk).ToNot(BeNil())

		disks, err := manager.disks(vmi)
		Expect(err).ToNot(HaveOccurred())
		Expect(disks).To(HaveLen(1))
		Expect(disks[0].disk.Alias.GetName()).To(Equal("root"))
		Expect(disks[0].path).To(Equal(volumepath.Filesystem("root")))
	})

	It("rejects a HostDisk that is not PVC-backed", func() {
		manager := NewOpenVMMDomainManager("", nil, nil, false).(*OpenVMMDomainManager)
		vmi := newVMI()
		vmi.Spec.Volumes[0].VolumeSource = v1.VolumeSource{
			HostDisk: &v1.HostDisk{Path: "/host/disk.img", Type: v1.HostDiskExists},
		}

		_, err := manager.disks(vmi)
		Expect(err).To(MatchError("OpenVMM PoC disk root has an unsupported volume source"))
	})

	It("uses a filesystem PVC as a virtio-blk root disk", func() {
		tempDir := GinkgoT().TempDir()
		manager, _ := newManager(tempDir)
		pvcDiskPath := filepath.Join(tempDir, "root-pvc", "disk.img")
		Expect(os.MkdirAll(filepath.Dir(pvcDiskPath), 0755)).To(Succeed())
		Expect(os.WriteFile(pvcDiskPath, []byte("disk"), 0600)).To(Succeed())
		manager.filesystemDiskPath = func(string) string { return pvcDiskPath }

		domain, args, err := manager.buildDomainAndCommand(newPVCVMI(), nil)
		Expect(err).ToNot(HaveOccurred())
		Expect(domain.Spec.Devices.Disks[0].Source.File).To(Equal(pvcDiskPath))
		Expect(args).To(ContainElements(
			"--virtio-blk", "file:"+pvcDiskPath+",pcie_port=disk0",
		))
	})

	It("passes a VHD filesystem PVC to VMBus SCSI through disk.img", func() {
		tempDir := GinkgoT().TempDir()
		manager, _ := newManager(tempDir)
		pvcDiskPath := filepath.Join(tempDir, "root-pvc", "disk.img")
		Expect(os.MkdirAll(filepath.Dir(pvcDiskPath), 0755)).To(Succeed())
		Expect(os.WriteFile(pvcDiskPath, []byte("vhd image"), 0600)).To(Succeed())
		manager.filesystemDiskPath = func(string) string { return pvcDiskPath }
		vmi := newPVCVMI()
		vmi.Spec.Domain.Devices.Disks[0].Disk.Bus = v1.DiskBusVMBus

		domain, args, err := manager.buildDomainAndCommand(vmi, nil)
		Expect(err).ToNot(HaveOccurred())
		Expect(domain.Spec.Devices.Disks[0].Source.File).To(Equal(pvcDiskPath))
		Expect(args).To(ContainElements(
			"--vmbus-scsi", "id=scsi0",
			"--disk", "file:"+pvcDiskPath+",on=scsi0",
		))
	})

	It("rejects unsupported root volume sources", func() {
		manager, _ := newManager(GinkgoT().TempDir())
		vmi := newVMI()
		vmi.Spec.Volumes[0].VolumeSource = v1.VolumeSource{}

		_, _, err := manager.buildDomainAndCommand(vmi, nil)
		Expect(err).To(MatchError("OpenVMM PoC disk root has an unsupported volume source"))
	})

	It("uses virtio-blk when the disk bus is unspecified", func() {
		manager, _ := newManager(GinkgoT().TempDir())
		vmi := newVMI()
		vmi.Spec.Domain.Devices.Disks[0].Disk.Bus = ""

		domain, args, err := manager.buildDomainAndCommand(vmi, nil)
		Expect(err).ToNot(HaveOccurred())
		Expect(domain.Spec.Devices.Disks[0].Target.Bus).To(Equal(v1.DiskBusVirtio))
		Expect(args).To(ContainElement("--virtio-blk"))
		Expect(args).ToNot(ContainElement("--vmbus-scsi"))
	})

	It("uses VMBus SCSI when the disk bus is vmbus", func() {
		manager, diskPath := newManager(GinkgoT().TempDir())
		vmi := newVMI()
		vmi.Spec.Domain.Devices.Disks[0].Disk.Bus = v1.DiskBusVMBus

		domain, args, err := manager.buildDomainAndCommand(vmi, nil)
		Expect(err).ToNot(HaveOccurred())
		Expect(domain.Spec.Devices.Disks[0].Target.Bus).To(Equal(v1.DiskBusVMBus))
		Expect(args).To(ContainElements(
			"--vmbus-scsi", "id=scsi0",
			"--disk", "file:"+diskPath+",ro,on=scsi0",
		))
		Expect(domain.Spec.Devices.Disks[0].ReadOnly).ToNot(BeNil())
		Expect(args).ToNot(ContainElement("--virtio-blk"))
		Expect(args).ToNot(ContainElement("rc0:disk0"))
	})

	It("attaches sysprep and cloud-init media to VMBus SCSI", func() {
		tempDir := GinkgoT().TempDir()
		manager, diskPath := newManager(tempDir)
		cloudInitPath := filepath.Join(tempDir, "nocloud.iso")
		sysprepPath := filepath.Join(tempDir, "sysprep.iso")
		Expect(os.WriteFile(cloudInitPath, []byte("cloud-init"), 0600)).To(Succeed())
		Expect(os.WriteFile(sysprepPath, []byte("sysprep"), 0600)).To(Succeed())
		manager.cloudInitIsoPath = func(cloudinit.DataSourceType, string, string) string { return cloudInitPath }
		manager.sysprepDiskPath = func(string) string { return sysprepPath }
		vmi := newVMI()
		vmi.Spec.Domain.Devices.Disks[0].Disk.Bus = v1.DiskBusVMBus
		vmi.Spec.Domain.Devices.Disks = append(vmi.Spec.Domain.Devices.Disks,
			v1.Disk{Name: "cloudinit", DiskDevice: v1.DiskDevice{CDRom: &v1.CDRomTarget{Bus: v1.DiskBusVMBus}}},
			v1.Disk{Name: "sysprep", DiskDevice: v1.DiskDevice{CDRom: &v1.CDRomTarget{Bus: v1.DiskBusVMBus}}},
		)
		vmi.Spec.Volumes = append(vmi.Spec.Volumes,
			v1.Volume{Name: "cloudinit", VolumeSource: v1.VolumeSource{CloudInitNoCloud: &v1.CloudInitNoCloudSource{UserData: "#cloud-config"}}},
			v1.Volume{Name: "sysprep", VolumeSource: v1.VolumeSource{Sysprep: &v1.SysprepSource{ConfigMap: &k8sv1.LocalObjectReference{Name: "answer-file"}}}},
		)

		domain, args, err := manager.buildDomainAndCommand(vmi, nil)
		Expect(err).ToNot(HaveOccurred())
		Expect(args).To(ContainElements(
			"--vmbus-scsi", "id=scsi0",
			"--disk", "file:"+diskPath+",ro,on=scsi0",
			"--disk", "file:"+cloudInitPath+",ro,dvd,on=scsi0",
			"--disk", "file:"+sysprepPath+",ro,dvd,on=scsi0",
		))
		Expect(domain.Spec.Devices.Disks).To(HaveLen(3))
		Expect(domain.Spec.Devices.Disks[1].Alias.GetName()).To(Equal("cloudinit"))
		Expect(domain.Spec.Devices.Disks[1].ReadOnly).ToNot(BeNil())
		Expect(domain.Spec.Devices.Disks[2].Alias.GetName()).To(Equal("sysprep"))
		Expect(domain.Spec.Devices.Disks[2].ReadOnly).ToNot(BeNil())
	})

	It("attaches cloud-init as a read-only VirtIO block device without VMBus disks", func() {
		tempDir := GinkgoT().TempDir()
		manager, rootPath := newManager(tempDir)
		cloudInitPath := filepath.Join(tempDir, "nocloud.iso")
		Expect(os.WriteFile(cloudInitPath, []byte("cloud-init"), 0600)).To(Succeed())
		manager.cloudInitIsoPath = func(cloudinit.DataSourceType, string, string) string { return cloudInitPath }
		vmi := newVMI()
		vmi.Spec.Domain.Devices.Disks = append(vmi.Spec.Domain.Devices.Disks, v1.Disk{
			Name:       "cloudinit",
			DiskDevice: v1.DiskDevice{Disk: &v1.DiskTarget{Bus: v1.DiskBusVirtio}},
		})
		vmi.Spec.Volumes = append(vmi.Spec.Volumes, v1.Volume{
			Name:         "cloudinit",
			VolumeSource: v1.VolumeSource{CloudInitNoCloud: &v1.CloudInitNoCloudSource{UserData: "#cloud-config"}},
		})

		domain, args, err := manager.buildDomainAndCommand(vmi, nil)
		Expect(err).ToNot(HaveOccurred())
		Expect(domain.Spec.Devices.Disks).To(HaveLen(2))
		Expect(args).To(ContainElements(
			"--pcie-root-port", "rc0:disk0",
			"--virtio-blk", "file:"+rootPath+",ro,pcie_port=disk0",
			"--pcie-root-port", "rc0:disk1",
			"--virtio-blk", "file:"+cloudInitPath+",ro,pcie_port=disk1",
		))
		Expect(args).ToNot(ContainElement("--vmbus-scsi"))
	})

	It("attaches VMBus sysprep media alongside a VirtIO OS disk", func() {
		tempDir := GinkgoT().TempDir()
		manager, rootPath := newManager(tempDir)
		sysprepPath := filepath.Join(tempDir, "sysprep.iso")
		Expect(os.WriteFile(sysprepPath, []byte("sysprep"), 0600)).To(Succeed())
		manager.sysprepDiskPath = func(string) string { return sysprepPath }
		vmi := newVMI()
		vmi.Spec.Domain.Devices.Disks = append(vmi.Spec.Domain.Devices.Disks, v1.Disk{
			Name:       "sysprep",
			DiskDevice: v1.DiskDevice{CDRom: &v1.CDRomTarget{Bus: v1.DiskBusVMBus}},
		})
		vmi.Spec.Volumes = append(vmi.Spec.Volumes, v1.Volume{
			Name:         "sysprep",
			VolumeSource: v1.VolumeSource{Sysprep: &v1.SysprepSource{ConfigMap: &k8sv1.LocalObjectReference{Name: "answer-file"}}},
		})

		_, args, err := manager.buildDomainAndCommand(vmi, nil)
		Expect(err).ToNot(HaveOccurred())
		Expect(args).To(ContainElements(
			"--pcie-root-port", "rc0:disk0",
			"--virtio-blk", "file:"+rootPath+",ro,pcie_port=disk0",
			"--vmbus-scsi", "id=scsi0",
			"--disk", "file:"+sysprepPath+",ro,dvd,on=scsi0",
		))
	})

	It("resolves disks by name rather than treating the first entry as root", func() {
		tempDir := GinkgoT().TempDir()
		manager, rootPath := newManager(tempDir)
		cloudInitPath := filepath.Join(tempDir, "nocloud.iso")
		Expect(os.WriteFile(cloudInitPath, []byte("cloud-init"), 0600)).To(Succeed())
		manager.cloudInitIsoPath = func(cloudinit.DataSourceType, string, string) string { return cloudInitPath }
		vmi := newVMI()
		vmi.Spec.Domain.Devices.Disks = append([]v1.Disk{{
			Name:       "cloudinit",
			DiskDevice: v1.DiskDevice{Disk: &v1.DiskTarget{Bus: v1.DiskBusVirtio}},
		}}, vmi.Spec.Domain.Devices.Disks...)
		vmi.Spec.Volumes = append(vmi.Spec.Volumes, v1.Volume{
			Name:         "cloudinit",
			VolumeSource: v1.VolumeSource{CloudInitNoCloud: &v1.CloudInitNoCloudSource{UserData: "#cloud-config"}},
		})

		domain, _, err := manager.buildDomainAndCommand(vmi, nil)
		Expect(err).ToNot(HaveOccurred())
		Expect(domain.Spec.Devices.Disks).To(HaveLen(2))
		Expect(domain.Spec.Devices.Disks[0].Alias.GetName()).To(Equal("cloudinit"))
		Expect(domain.Spec.Devices.Disks[0].Source.File).To(Equal(cloudInitPath))
		Expect(domain.Spec.Devices.Disks[1].Alias.GetName()).To(Equal("root"))
		Expect(domain.Spec.Devices.Disks[1].Source.File).To(Equal(rootPath))
	})

	It("builds an OpenVMM UEFI command without requiring a kernel", func() {
		tempDir := GinkgoT().TempDir()
		manager, diskPath := newManager(tempDir)
		vmi := newVMI()
		vmi.Spec.Domain.Firmware.KernelBoot = nil
		secureBoot := false
		vmi.Spec.Domain.Firmware.Bootloader = &v1.Bootloader{EFI: &v1.EFI{SecureBoot: &secureBoot}}

		domain, args, err := manager.buildDomainAndCommand(vmi, nil)
		Expect(err).ToNot(HaveOccurred())
		Expect(domain.Spec.OS.Kernel).To(BeEmpty())
		Expect(domain.Spec.OS.KernelArgs).To(BeEmpty())
		Expect(domain.Spec.OS.BootLoader).To(Equal(&api.Loader{Path: openVMMUEFIFirmwarePath}))
		Expect(args).To(ContainElements(
			"--uefi", "--uefi-firmware", openVMMUEFIFirmwarePath,
			"--pcie-root-complex", "rc0",
			"--pcie-root-port", "rc0:disk0",
			"--virtio-blk", "file:"+diskPath+",ro,pcie_port=disk0",
		))
		Expect(args).ToNot(ContainElement("--secure-boot"))
		Expect(args).ToNot(ContainElement("--custom-uefi-json"))
	})

	DescribeTable("enables secure boot with the architecture-specific UEFI template",
		func(architecture, templatePath string) {
			manager, _ := newManager(GinkgoT().TempDir())
			vmi := newVMI()
			vmi.Spec.Architecture = architecture
			vmi.Spec.Domain.Firmware.KernelBoot = nil
			secureBoot := true
			vmi.Spec.Domain.Firmware.Bootloader = &v1.Bootloader{EFI: &v1.EFI{SecureBoot: &secureBoot}}

			_, args, err := manager.buildDomainAndCommand(vmi, nil)
			Expect(err).ToNot(HaveOccurred())
			Expect(args).To(ContainElements(
				"--secure-boot",
				"--custom-uefi-json", templatePath,
			))
		},
		Entry("for amd64", "amd64", openVMMX64UEFITemplatePath),
		Entry("for arm64", "arm64", openVMMAArch64UEFITemplatePath),
	)

	It("rejects secure boot for an unsupported architecture", func() {
		manager, _ := newManager(GinkgoT().TempDir())
		vmi := newVMI()
		vmi.Spec.Architecture = "s390x"
		vmi.Spec.Domain.Firmware.KernelBoot = nil
		secureBoot := true
		vmi.Spec.Domain.Firmware.Bootloader = &v1.Bootloader{EFI: &v1.EFI{SecureBoot: &secureBoot}}

		_, _, err := manager.buildDomainAndCommand(vmi, nil)
		Expect(err).To(MatchError(`OpenVMM secure boot does not support architecture "s390x"`))
	})

	It("disables the OpenVMM VNC server when graphics auto-attachment is disabled", func() {
		manager, _ := newManager(GinkgoT().TempDir())
		vmi := newVMI()
		autoattachGraphics := false
		vmi.Spec.Domain.Devices.AutoattachGraphicsDevice = &autoattachGraphics

		_, args, err := manager.buildDomainAndCommand(vmi, nil)
		Expect(err).ToNot(HaveOccurred())
		Expect(args).ToNot(ContainElements("--vnc-listen", "--vnc-port"))
	})

	It("proxies the VNC unix socket to the OpenVMM TCP listener", func() {
		tempDir := GinkgoT().TempDir()
		manager, _ := newManager(tempDir)
		backend, err := net.Listen("tcp", "127.0.0.1:0")
		Expect(err).ToNot(HaveOccurred())
		defer backend.Close()
		manager.vncTargetAddress = backend.Addr().String()

		go func() {
			conn, acceptErr := backend.Accept()
			if acceptErr != nil {
				return
			}
			defer conn.Close()
			_, _ = io.Copy(conn, conn)
		}()

		vncDir := filepath.Join(tempDir, "console", "test-uid")
		Expect(os.MkdirAll(vncDir, 0755)).To(Succeed())
		Expect(manager.startVNCProxyLocked(types.UID("test-uid"))).To(Succeed())
		defer manager.stopVNCProxyLocked()

		client, err := net.Dial("unix", filepath.Join(vncDir, openVMMVNCSocket))
		Expect(err).ToNot(HaveOccurred())
		defer client.Close()
		Expect(client.SetDeadline(time.Now().Add(time.Second))).To(Succeed())
		Expect(client.Write([]byte("RFB test"))).To(Equal(8))
		response := make([]byte, 8)
		_, err = io.ReadFull(client, response)
		Expect(err).ToNot(HaveOccurred())
		Expect(response).To(Equal([]byte("RFB test")))
	})
	It("rejects a VMI without an external kernel path", func() {
		manager, _ := newManager(GinkgoT().TempDir())
		vmi := newVMI()
		vmi.Spec.Domain.Firmware.KernelBoot.Container.KernelPath = ""

		_, _, err := manager.buildDomainAndCommand(vmi, nil)
		Expect(err).To(MatchError("OpenVMM requires an external kernel path"))
	})

	It("rejects a VMI without external kernel boot configuration", func() {
		manager, _ := newManager(GinkgoT().TempDir())
		vmi := newVMI()
		vmi.Spec.Domain.Firmware.KernelBoot = nil

		_, _, err := manager.buildDomainAndCommand(vmi, nil)
		Expect(err).To(MatchError("OpenVMM requires an external kernel boot container"))
	})

	It("rejects a VMI without an external kernel boot container", func() {
		manager, _ := newManager(GinkgoT().TempDir())
		vmi := newVMI()
		vmi.Spec.Domain.Firmware.KernelBoot.Container = nil

		_, _, err := manager.buildDomainAndCommand(vmi, nil)
		Expect(err).To(MatchError("OpenVMM requires an external kernel boot container"))
	})

	It("omits empty kernel arguments", func() {
		manager, _ := newManager(GinkgoT().TempDir())
		vmi := newVMI()
		vmi.Spec.Domain.Firmware.KernelBoot.KernelArgs = ""

		domain, args, err := manager.buildDomainAndCommand(vmi, nil)
		Expect(err).ToNot(HaveOccurred())
		Expect(domain.Spec.OS.KernelArgs).To(BeEmpty())
		Expect(args).ToNot(ContainElement("-c"))
	})

	It("places a TAP-backed virtio-net device on its own root port", func() {
		tempDir := GinkgoT().TempDir()
		manager, _ := newManager(tempDir)
		vmi := newVMI()
		vmi.Spec.Domain.Devices.Interfaces = []v1.Interface{{Name: "default", InterfaceBindingMethod: v1.InterfaceBindingMethod{Bridge: &v1.InterfaceBridge{}}}}
		vmi.Spec.Networks = []v1.Network{{Name: "default", NetworkSource: v1.NetworkSource{Pod: &v1.PodNetwork{}}}}
		manager.networkSetup = func(_ *v1.VirtualMachineInstance, domain *api.Domain, _ *cmdv1.VirtualMachineOptions) (string, error) {
			domain.Spec.Devices.Interfaces = []api.Interface{{MAC: &api.MAC{MAC: "00:15:5d:12:12:13"}}}
			return "tap0", nil
		}

		_, args, err := manager.buildDomainAndCommand(vmi, nil)
		Expect(err).ToNot(HaveOccurred())
		Expect(args).To(ContainElements(
			"rc0:net0",
			"pcie_port=net0:mac=00-15-5D-12-12-13:tap:tap0",
		))
	})

	It("creates a PCIe root complex for virtio-net with a VMBus disk", func() {
		manager, _ := newManager(GinkgoT().TempDir())
		vmi := newVMI()
		vmi.Spec.Domain.Devices.Disks[0].Disk.Bus = v1.DiskBusVMBus
		vmi.Spec.Domain.Devices.Interfaces = []v1.Interface{{Name: "default", InterfaceBindingMethod: v1.InterfaceBindingMethod{Bridge: &v1.InterfaceBridge{}}}}
		vmi.Spec.Networks = []v1.Network{{Name: "default", NetworkSource: v1.NetworkSource{Pod: &v1.PodNetwork{}}}}
		manager.networkSetup = func(_ *v1.VirtualMachineInstance, domain *api.Domain, _ *cmdv1.VirtualMachineOptions) (string, error) {
			domain.Spec.Devices.Interfaces = []api.Interface{{MAC: &api.MAC{MAC: "00:15:5d:12:12:13"}}}
			return "tap0", nil
		}

		_, args, err := manager.buildDomainAndCommand(vmi, nil)
		Expect(err).ToNot(HaveOccurred())
		Expect(args).To(ContainElements(
			"--pcie-root-complex", "rc0",
			"--pcie-root-port", "rc0:net0",
			"--virtio-net", "pcie_port=net0:mac=00-15-5D-12-12-13:tap:tap0",
		))
		Expect(args).ToNot(ContainElement("rc0:disk0"))
	})

	It("uses a TAP-backed VMBus network without PCIe arguments", func() {
		manager, _ := newManager(GinkgoT().TempDir())
		vmi := newVMI()
		vmi.Spec.Domain.Devices.Disks[0].Disk.Bus = v1.DiskBusVMBus
		vmi.Spec.Domain.Devices.Interfaces = []v1.Interface{{
			Name:                   "default",
			Model:                  v1.VMBus,
			InterfaceBindingMethod: v1.InterfaceBindingMethod{Bridge: &v1.InterfaceBridge{}},
		}}
		vmi.Spec.Networks = []v1.Network{{Name: "default", NetworkSource: v1.NetworkSource{Pod: &v1.PodNetwork{}}}}
		manager.networkSetup = func(_ *v1.VirtualMachineInstance, domain *api.Domain, _ *cmdv1.VirtualMachineOptions) (string, error) {
			domain.Spec.Devices.Interfaces = []api.Interface{{MAC: &api.MAC{MAC: "00:15:5d:12:12:13"}}}
			return "tap0", nil
		}

		_, args, err := manager.buildDomainAndCommand(vmi, nil)
		Expect(err).ToNot(HaveOccurred())
		Expect(args).To(ContainElements("--net", "mac=00-15-5D-12-12-13:tap:tap0"))
		Expect(args).ToNot(ContainElement("--virtio-net"))
		Expect(args).ToNot(ContainElement("--pcie-root-port"))
		Expect(args).ToNot(ContainElement("--pcie-root-complex"))
	})

	It("links an ImageVolume disk before resolving the root disk", func() {
		tempDir := GinkgoT().TempDir()
		manager, diskPath := newManager(tempDir)
		Expect(os.Remove(diskPath)).To(Succeed())
		imageVolumeDisk := filepath.Join(tempDir, "provisioned-image.qcow2")
		Expect(os.WriteFile(imageVolumeDisk, []byte("disk"), 0600)).To(Succeed())
		manager.imageVolumeEnabled = true
		manager.imageVolumeDiskPath = func(int, string) (*safepath.Path, error) {
			return safepath.JoinAndResolveWithRelativeRoot("/", imageVolumeDisk)
		}
		manager.imageVolumeKernelPath = func(string) (*safepath.Path, error) {
			return safepath.JoinAndResolveWithRelativeRoot("/", manager.kernelPath("/boot/vmlinuz"))
		}
		manager.commandFactory = func(string, ...string) *exec.Cmd {
			return exec.Command("/bin/sh", "-c", "exit 0")
		}

		_, err := manager.SyncVMI(newVMI(), false, nil)
		Expect(err).ToNot(HaveOccurred())
		linkedDisk, err := os.Readlink(diskPath)
		Expect(err).ToNot(HaveOccurred())
		Expect(linkedDisk).To(Equal(imageVolumeDisk))
	})

	It("links an ImageVolume kernel before building the command", func() {
		tempDir := GinkgoT().TempDir()
		manager, diskPath := newManager(tempDir)
		kernelPath := manager.kernelPath("/boot/vmlinuz")
		Expect(os.Remove(kernelPath)).To(Succeed())
		imageVolumeKernel := filepath.Join(tempDir, "image-volume-vmlinuz")
		Expect(os.WriteFile(imageVolumeKernel, []byte("kernel"), 0600)).To(Succeed())
		manager.imageVolumeEnabled = true
		manager.imageVolumeDiskPath = func(int, string) (*safepath.Path, error) {
			return safepath.JoinAndResolveWithRelativeRoot("/", diskPath)
		}
		manager.imageVolumeKernelPath = func(string) (*safepath.Path, error) {
			return safepath.JoinAndResolveWithRelativeRoot("/", imageVolumeKernel)
		}
		manager.commandFactory = func(string, ...string) *exec.Cmd {
			return exec.Command("/bin/sh", "-c", "exit 0")
		}

		_, err := manager.SyncVMI(newVMI(), false, nil)
		Expect(err).ToNot(HaveOccurred())
		linkedKernel, err := os.Readlink(kernelPath)
		Expect(err).ToNot(HaveOccurred())
		Expect(linkedKernel).To(Equal(imageVolumeKernel))
	})

	It("persists OpenVMM stderr for later inspection", func() {
		tempDir := GinkgoT().TempDir()
		manager, _ := newManager(tempDir)
		manager.commandFactory = func(string, ...string) *exec.Cmd {
			return exec.Command("/bin/sh", "-c", "echo openvmm-failure >&2; exit 1")
		}

		_, err := manager.SyncVMI(newVMI(), false, nil)
		Expect(err).ToNot(HaveOccurred())
		stderrPath := filepath.Join(tempDir, "console", "test-uid", openVMMStderrFile)
		Eventually(func() string {
			contents, _ := os.ReadFile(stderrPath)
			return string(contents)
		}).Should(Equal("openvmm-failure\n"))
	})

	It("provides OpenVMM with a controlling terminal", func() {
		tempDir := GinkgoT().TempDir()
		manager, _ := newManager(tempDir)
		manager.commandFactory = func(string, ...string) *exec.Cmd {
			return exec.Command("/bin/sh", "-c", "test -t 0 && test -t 1 || { echo missing-tty >&2; exit 1; }")
		}

		_, err := manager.SyncVMI(newVMI(), false, nil)
		Expect(err).ToNot(HaveOccurred())
		stderrPath := filepath.Join(tempDir, "console", "test-uid", openVMMStderrFile)
		Consistently(func() string {
			contents, _ := os.ReadFile(stderrPath)
			return string(contents)
		}).Should(BeEmpty())
	})

	It("starts OpenVMM only once across concurrent SyncVMI calls", func() {
		tempDir := GinkgoT().TempDir()
		manager, _ := newManager(tempDir)
		var starts atomic.Int32
		manager.commandFactory = func(string, ...string) *exec.Cmd {
			starts.Add(1)
			return exec.Command("/bin/sh", "-c", "exit 0")
		}

		vmi := newVMI()
		const syncCount = 8
		var waitGroup sync.WaitGroup
		errors := make(chan error, syncCount)
		for range syncCount {
			waitGroup.Add(1)
			go func() {
				defer waitGroup.Done()
				_, err := manager.SyncVMI(vmi, false, nil)
				errors <- err
			}()
		}
		waitGroup.Wait()
		close(errors)
		for err := range errors {
			Expect(err).ToNot(HaveOccurred())
		}
		Expect(starts.Load()).To(Equal(int32(1)))
	})

	Describe("guest execution", func() {
		newRunningManager := func() *OpenVMMDomainManager {
			manager, _ := newManager(GinkgoT().TempDir())
			domain, _, err := manager.buildDomainAndCommand(newVMI(), nil)
			Expect(err).ToNot(HaveOccurred())
			manager.domain = domain
			manager.state = openVMMRunning
			return manager
		}

		startGuestAgent := func(manager *OpenVMMDomainManager, handler func(net.Conn, *json.Decoder)) {
			listener, err := net.Listen("unix", filepath.Join(manager.socketsDir, openVMMCOM2Socket))
			Expect(err).ToNot(HaveOccurred())
			done := make(chan struct{})
			DeferCleanup(func() {
				Expect(listener.Close()).To(Succeed())
				Eventually(done).Should(BeClosed())
			})
			go func() {
				defer GinkgoRecover()
				defer close(done)
				conn, err := listener.Accept()
				Expect(err).ToNot(HaveOccurred())
				defer conn.Close()
				Expect(conn.SetDeadline(time.Now().Add(5 * time.Second))).To(Succeed())
				handler(conn, json.NewDecoder(conn))
			}()
		}

		It("sends guest-exec without a handshake, waits for replies, polls the returned PID, and decodes stdout and stderr", func() {
			manager := newRunningManager()
			command := `C:\Windows\System32\cmd.exe`
			args := []string{"/c", "echo \"hello\"\nnext", `C:\Program Files\app`}
			startGuestAgent(manager, func(conn net.Conn, decoder *json.Decoder) {
				var request struct {
					Execute   string `json:"execute"`
					Arguments struct {
						Path          string   `json:"path"`
						Arg           []string `json:"arg"`
						CaptureOutput bool     `json:"capture-output"`
					} `json:"arguments"`
				}
				Expect(decoder.Decode(&request)).To(Succeed())
				Expect(request.Execute).To(Equal("guest-exec"))
				Expect(request.Arguments.Path).To(Equal(command))
				Expect(request.Arguments.Arg).To(Equal(args))
				Expect(request.Arguments.CaptureOutput).To(BeTrue())
				_, err := io.WriteString(conn, `{"return":`)
				Expect(err).ToNot(HaveOccurred())
				time.Sleep(30 * time.Millisecond)
				_, err = io.WriteString(conn, "{\"pid\":42}}\n")
				Expect(err).ToNot(HaveOccurred())
				for i := range 2 {
					var statusRequest struct {
						Execute   string `json:"execute"`
						Arguments struct {
							PID int `json:"pid"`
						} `json:"arguments"`
					}
					Expect(decoder.Decode(&statusRequest)).To(Succeed())
					Expect(statusRequest.Execute).To(Equal("guest-exec-status"))
					Expect(statusRequest.Arguments.PID).To(Equal(42))
					if i == 0 {
						_, err = io.WriteString(conn, "{\"return\":{\"exited\":false}}\n")
					} else {
						_, err = fmt.Fprintf(conn, "{\"return\":{\"exited\":true,\"exitcode\":0,\"out-data\":%q,\"err-data\":%q}}\n", base64.StdEncoding.EncodeToString([]byte("guest output\r\n")), base64.StdEncoding.EncodeToString([]byte("guest diagnostic\r\n")))
					}
					Expect(err).ToNot(HaveOccurred())
				}
			})

			output, stderr, err := manager.Exec(manager.domain.Spec.Name, command, args, 2)
			Expect(err).ToNot(HaveOccurred())
			Expect(output).To(Equal("guest output\r\n"))
			Expect(stderr).To(Equal("guest diagnostic\r\n"))
		})

		DescribeTable("propagates guest and protocol failures",
			func(execReply, statusReply, expectedOutput, expectedStderr, expectedError string, expectedExitCode int) {
				manager := newRunningManager()
				startGuestAgent(manager, func(conn net.Conn, decoder *json.Decoder) {
					var request json.RawMessage
					Expect(decoder.Decode(&request)).To(Succeed())
					_, err := io.WriteString(conn, execReply+"\n")
					Expect(err).ToNot(HaveOccurred())
					if statusReply != "" {
						Expect(decoder.Decode(&request)).To(Succeed())
						_, err = io.WriteString(conn, statusReply+"\n")
						Expect(err).ToNot(HaveOccurred())
					}
				})

				output, stderr, err := manager.Exec(manager.domain.Spec.Name, "cmd.exe", nil, 2)
				Expect(output).To(Equal(expectedOutput))
				Expect(stderr).To(Equal(expectedStderr))
				if expectedExitCode != 0 {
					var exitCode agent.ExecExitCode
					Expect(errors.As(err, &exitCode)).To(BeTrue())
					Expect(exitCode.ExitCode).To(Equal(expectedExitCode))
				} else {
					Expect(err).To(MatchError(ContainSubstring(expectedError)))
				}
			},
			Entry("nonzero exit code retains stdout", `{"return":{"pid":42}}`, `{"return":{"exited":true,"exitcode":7,"out-data":"b3V0cHV0"}}`, "output", "", "", 7),
			Entry("nonzero exit code retains both streams", `{"return":{"pid":42}}`, `{"return":{"exited":true,"exitcode":7,"out-data":"b3V0cHV0","err-data":"ZXJyb3I="}}`, "output", "error", "", 7),
			Entry("stderr does not replace empty stdout", `{"return":{"pid":42}}`, `{"return":{"exited":true,"exitcode":7,"err-data":"ZXJyb3I="}}`, "", "error", "", 7),
			Entry("invalid PID", `{"return":{"pid":0}}`, "", "", "", "expected a positive PID", 0),
			Entry("missing PID", `{"return":{}}`, "", "", "", "expected a positive PID", 0),
			Entry("null PID", `{"return":{"pid":null}}`, "", "", "", "expected a positive PID", 0),
			Entry("echoed request instead of a reply", `{"execute":"guest-exec","arguments":{"path":"cmd.exe"}}`, "", "", "", "no return value", 0),
			Entry("negative exit code", `{"return":{"pid":42}}`, `{"return":{"exited":true,"exitcode":-1}}`, "", "", "invalid exit code", 0),
			Entry("guest-exec error", `{"error":{"class":"GenericError","desc":"command not found"}}`, "", "", "", "command not found", 0),
			Entry("guest-exec-status error", `{"return":{"pid":42}}`, `{"error":{"class":"GenericError","desc":"PID not found"}}`, "", "", "PID not found", 0),
			Entry("missing return value", `{}`, "", "", "", "no return value", 0),
			Entry("malformed JSON", `not-json`, "", "", "", "reading OpenVMM guest agent response", 0),
			Entry("invalid base64", `{"return":{"pid":42}}`, `{"return":{"exited":true,"exitcode":0,"out-data":"!!!"}}`, "", "", "illegal base64", 0),
			Entry("invalid stderr base64", `{"return":{"pid":42}}`, `{"return":{"exited":true,"exitcode":0,"err-data":"!!!"}}`, "", "", "illegal base64", 0),
		)

		It("times out when the guest agent does not respond", func() {
			manager := newRunningManager()
			startGuestAgent(manager, func(conn net.Conn, decoder *json.Decoder) {
				var request json.RawMessage
				Expect(decoder.Decode(&request)).To(Succeed())
				Expect(decoder.Decode(&request)).To(MatchError(io.EOF))
			})

			start := time.Now()
			_, _, err := manager.Exec(manager.domain.Spec.Name, "cmd.exe", nil, 1)
			var netErr net.Error
			Expect(errors.As(err, &netErr)).To(BeTrue())
			Expect(netErr.Timeout()).To(BeTrue())
			Expect(time.Since(start)).To(BeNumerically("<", 1500*time.Millisecond))
		})

		It("times out polling a command that does not exit", func() {
			manager := newRunningManager()
			startGuestAgent(manager, func(conn net.Conn, decoder *json.Decoder) {
				var request json.RawMessage
				Expect(decoder.Decode(&request)).To(Succeed())
				_, err := io.WriteString(conn, "{\"return\":{\"pid\":42}}\n")
				Expect(err).ToNot(HaveOccurred())
				for {
					err := decoder.Decode(&request)
					if errors.Is(err, io.EOF) {
						return
					}
					Expect(err).ToNot(HaveOccurred())
					_, err = io.WriteString(conn, "{\"return\":{\"exited\":false}}\n")
					Expect(err).ToNot(HaveOccurred())
				}
			})

			start := time.Now()
			_, _, err := manager.Exec(manager.domain.Spec.Name, "cmd.exe", nil, 1)
			Expect(err).To(MatchError(ContainSubstring("Timed out waiting for guest pid [42]")))
			Expect(time.Since(start)).To(BeNumerically("<", 1500*time.Millisecond))
		})

		It("bounds waiting for another Exec call by the caller's timeout", func() {
			manager := newRunningManager()
			manager.guestExecLock <- struct{}{}
			defer func() { <-manager.guestExecLock }()

			start := time.Now()
			_, _, err := manager.Exec(manager.domain.Spec.Name, "cmd.exe", nil, 1)
			Expect(err).To(MatchError(ContainSubstring("waiting for OpenVMM guest agent")))
			Expect(time.Since(start)).To(BeNumerically("<", 1500*time.Millisecond))
		})

		It("reports a disconnected guest agent instead of successful empty output", func() {
			manager := newRunningManager()
			startGuestAgent(manager, func(conn net.Conn, decoder *json.Decoder) {
				var request json.RawMessage
				Expect(decoder.Decode(&request)).To(Succeed())
			})

			_, _, err := manager.Exec(manager.domain.Spec.Name, "cmd.exe", nil, 2)
			Expect(errors.Is(err, io.EOF)).To(BeTrue())
		})

		It("rejects an invalid timeout without connecting", func() {
			manager := newRunningManager()
			for _, timeout := range []int32{0, -1} {
				_, _, err := manager.Exec(manager.domain.Spec.Name, "cmd.exe", nil, timeout)
				Expect(err).To(MatchError("guest execution timeout must be positive"))
			}
		})

		It("reports an unavailable socket", func() {
			manager := newRunningManager()
			_, _, err := manager.Exec(manager.domain.Spec.Name, "cmd.exe", nil, 1)
			Expect(err).To(MatchError(ContainSubstring("connecting to OpenVMM guest agent")))
		})

		It("does not execute in a different or stopped domain", func() {
			manager := newRunningManager()
			_, _, err := manager.Exec("other-domain", "cmd.exe", nil, 1)
			Expect(err).To(MatchError(ContainSubstring("is not running")))
			manager.state = openVMMStopped
			_, _, err = manager.Exec(manager.domain.Spec.Name, "cmd.exe", nil, 1)
			Expect(err).To(MatchError(ContainSubstring("is not running")))
		})
	})
})
