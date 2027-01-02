/*
Copyright 2025 Ross Golder
*/

package domain

import (
	"context"
	"encoding/xml"
	"fmt"
	"regexp"
	"strings"

	xpcontroller "github.com/crossplane/crossplane-runtime/v2/pkg/controller"
	"github.com/crossplane/crossplane-runtime/v2/pkg/event"
	"github.com/crossplane/crossplane-runtime/v2/pkg/logging"
	"github.com/crossplane/crossplane-runtime/v2/pkg/reconciler/managed"
	"github.com/crossplane/crossplane-runtime/v2/pkg/resource"
	xpv1 "github.com/crossplane/crossplane/apis/v2/core/v2"
	"github.com/pkg/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/rossigee/provider-libvirt/apis/v1beta1"
	"github.com/rossigee/provider-libvirt/internal/clients"
	"github.com/rossigee/provider-libvirt/internal/features"
	"libvirt.org/go/libvirt"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Setup adds a controller that reconciles Domain managed resources.
func Setup(mgr ctrl.Manager, o xpcontroller.Options) error {
	name := managed.ControllerName(v1beta1.DomainGroupKind.String())

	opts := []managed.ReconcilerOption{
		managed.WithExternalConnector(&connector{
			kube:         mgr.GetClient(),
			usage:        resource.TrackerFn(func(ctx context.Context, mg resource.Managed) error { return nil }),
			newServiceFn: clients.GetLibvirtClient,
			logger:       o.Logger.WithValues("controller", name),
		}),
		managed.WithLogger(o.Logger.WithValues("controller", name)),
		managed.WithPollInterval(o.PollInterval),
		managed.WithRecorder(event.NewAPIRecorder(mgr.GetEventRecorder(name))),
	}
	if o.Features.Enabled(features.EnableAlphaManagementPolicies) {
		opts = append(opts, managed.WithManagementPolicies())
	}
	r := managed.NewReconciler(mgr,
		resource.ManagedKind(v1beta1.DomainGroupVersionKind),
		opts...)

	return ctrl.NewControllerManagedBy(mgr).
		Named(name).
		For(&v1beta1.Domain{}).
		Complete(r)
}

type connector struct {
	kube         client.Client
	usage        resource.Tracker
	newServiceFn func(ctx context.Context, kube client.Client, mg resource.Managed) (*clients.LibvirtClient, error)
	logger       logging.Logger
}

func (c *connector) Connect(ctx context.Context, mg resource.Managed) (managed.ExternalClient, error) {
	if err := c.usage.Track(ctx, mg); err != nil {
		return nil, errors.Wrap(err, "cannot track provider config usage")
	}

	libvirtClient, err := c.newServiceFn(ctx, c.kube, mg)
	if err != nil {
		// Connection errors are handled by GetLibvirtClient with backoff logic
		// Return as-is so managed reconciler can handle requeue
		return nil, err
	}

	return &external{client: libvirtClient, kube: c.kube, logger: c.logger}, nil
}

// DomainClient defines libvirt operations needed for domains
type DomainClient interface {
	DomainLookupByName(name string) (*libvirt.Domain, error)
	DomainDefineXML(xml string) (*libvirt.Domain, error)
	DomainGetXMLDesc(d *libvirt.Domain, flags uint32) (string, error)
	DomainCreate(d *libvirt.Domain) error
	DomainSetAutostart(d *libvirt.Domain, autostart int) error
	DomainShutdown(d *libvirt.Domain) error
	DomainDestroy(d *libvirt.Domain) error
	DomainUndefine(d *libvirt.Domain) error
	DomainManagedSaveRemove(d *libvirt.Domain) error
	Close() error
}

type external struct {
	client DomainClient
	kube   client.Client // Kubernetes client for resolving references
	logger logging.Logger
}

// isManagedSaveUndefineError reports whether err is libvirt's refusal to
// undefine a domain that still has a managed save image (a guest suspended
// with virsh save). libvirt raises VIR_ERR_OPERATION_INVALID with
// "Refusing to undefine while domain managed save image exists"; until the
// save image is dropped the undefine can never succeed, so a VM deletion
// would otherwise block forever.
func isManagedSaveUndefineError(err error) bool {
	if err == nil || !errors.Is(err, libvirt.ERR_OPERATION_INVALID) {
		return false
	}
	return strings.Contains(err.Error(), "managed save image")
}

// undefineDomain undefines the domain. When libvirt refuses because the
// domain still has a managed save image, the save image is removed and the
// undefine retried once.
func (c *external) undefineDomain(domain *libvirt.Domain, name string) error {
	err := c.client.DomainUndefine(domain)
	if err == nil || !isManagedSaveUndefineError(err) {
		return err
	}
	c.logger.Info("Undefine refused by managed save image; removing it and retrying", "domain", name)
	if err := c.client.DomainManagedSaveRemove(domain); err != nil {
		return errors.Wrap(err, "cannot remove managed save image")
	}
	return c.client.DomainUndefine(domain)
}

func (c *external) Observe(ctx context.Context, mg resource.Managed) (managed.ExternalObservation, error) {
	cr, ok := mg.(*v1beta1.Domain)
	if !ok {
		return managed.ExternalObservation{}, errors.New("managed resource is not a Domain custom resource")
	}

	// Try to lookup domain by name
	domain, err := c.client.DomainLookupByName(cr.Spec.ForProvider.Name)
	if err != nil {
		if clients.IsNotFound(err) {
			return managed.ExternalObservation{ResourceExists: false}, nil
		}
		return managed.ExternalObservation{}, err
	}

	// Get domain state
	state, _, err := domain.GetState()
	if err != nil {
		return managed.ExternalObservation{}, err
	}

	domainState := state

	// Update status
	cr.Status.AtProvider.State = formatDomainState(domainState)
	uuid, err := domain.GetUUIDString()
	if err != nil {
		return managed.ExternalObservation{}, err
	}
	cr.Status.AtProvider.UUID = uuid

	// Get current XML and parse for disk information
	currentXML, err := domain.GetXMLDesc(0)
	if err != nil {
		return managed.ExternalObservation{}, errors.Wrap(err, "cannot get current domain XML")
	}

	// Parse disks from domain XML
	disks, err := c.parseDisksFromXML(currentXML)
	if err != nil {
		c.logger.Info("Failed to parse disks from XML, ignoring", "error", err)
		disks = nil
	}
	cr.Status.AtProvider.Disks = disks

	// Check for zombie condition: domain running but has no disks
	// but CR expects disks (via VolumeRef or File)
	crHasDisks := len(cr.Spec.ForProvider.Disk) > 0
	for _, d := range cr.Spec.ForProvider.Disk {
		if d.VolumeRef != nil && d.VolumeRef.Name != "" {
			crHasDisks = true
			break
		}
		if d.File != "" {
			crHasDisks = true
			break
		}
	}

	needsDiskFix := domainState == libvirt.DOMAIN_RUNNING && len(disks) == 0 && crHasDisks

	if needsDiskFix {
		c.logger.Info("WARNING: Domain is running with no disks attached - needs disk fix", "domain", cr.Name)
		cr.Status.SetConditions(
			xpv1.Available(),
			xpv1.Condition{
				Type:               "ZombieRisk",
				Status:             "True",
				Reason:             "NoDisksAttached",
				Message:            "Domain is running but has no boot disk attached",
				LastTransitionTime: metav1.Now(),
			},
		)
		// Signal that an update is needed to fix the disk attachment
		return managed.ExternalObservation{
			ResourceExists:   true,
			ResourceUpToDate: false,
		}, nil
	}

	cr.Status.SetConditions(xpv1.Available())

	return managed.ExternalObservation{
		ResourceExists:   true,
		ResourceUpToDate: true,
	}, nil
}

// domainXML is a minimal struct to parse disk elements from libvirt domain XML
type domainXML struct {
	CPU *struct {
		Mode  string `xml:"mode,attr"`
		Match string `xml:"match,attr"`
		Check string `xml:"check,attr"`
		Model string `xml:"model"`
	} `xml:"cpu"`
	Devices struct {
		Disks []diskXML `xml:"disk"`
	} `xml:"devices"`
}

type diskXML struct {
	Device string `xml:"device,attr"`
	Type   string `xml:"type,attr"`
	Source struct {
		File string `xml:"file,attr"`
		Dev  string `xml:"dev,attr"`
	} `xml:"source"`
	Target struct {
		Dev string `xml:"dev,attr"`
	} `xml:"target"`
	Boot *struct {
		Order int `xml:"order,attr"`
	} `xml:"boot"`
}

func (c *external) parseDisksFromXML(xmlData string) ([]v1beta1.DiskInfo, error) {
	var domain domainXML
	if err := xml.Unmarshal([]byte(xmlData), &domain); err != nil {
		return nil, errors.Wrap(err, "failed to parse domain XML for disks")
	}

	disks := make([]v1beta1.DiskInfo, 0, len(domain.Devices.Disks))
	for _, d := range domain.Devices.Disks {
		diskInfo := v1beta1.DiskInfo{
			Device: d.Target.Dev,
			Type:   d.Device,
		}
		if d.Source.File != "" {
			diskInfo.Source = d.Source.File
		} else if d.Source.Dev != "" {
			diskInfo.Source = d.Source.Dev
		}
		if d.Boot != nil && d.Boot.Order > 0 {
			order := int32(d.Boot.Order)
			diskInfo.BootOrder = &order
		}
		disks = append(disks, diskInfo)
	}

	return disks, nil
}

// hasCPUChanged checks if the CPU configuration in the domain XML differs from the desired CPU spec
func (c *external) hasCPUChanged(xmlData string, desiredCPU *v1beta1.DomainCPU) (bool, error) {
	var domain domainXML
	if err := xml.Unmarshal([]byte(xmlData), &domain); err != nil {
		return false, errors.Wrap(err, "failed to parse domain XML for CPU")
	}

	// Build desired CPU values with defaults
	desiredMode := "custom"
	desiredModel := "EPYC"
	desiredCheck := "none"

	if desiredCPU != nil {
		if desiredCPU.Mode != "" {
			desiredMode = desiredCPU.Mode
		}
		if desiredCPU.Model != "" {
			desiredModel = desiredCPU.Model
		}
		if desiredCPU.Check != "" {
			desiredCheck = desiredCPU.Check
		}
	}

	// If no CPU in desired spec and no CPU in current XML, no change
	if desiredCPU == nil && domain.CPU == nil {
		return false, nil
	}

	// If CPU doesn't exist in current XML but is desired, it has changed
	if domain.CPU == nil {
		return true, nil
	}

	// Compare mode
	currentMode := domain.CPU.Mode
	if currentMode != desiredMode {
		return true, nil
	}

	// For host-passthrough mode, only mode matters
	if desiredMode == "host-passthrough" {
		return false, nil
	}

	// For custom mode, also compare model and check
	currentModel := domain.CPU.Model
	if currentModel != desiredModel {
		return true, nil
	}

	currentCheck := domain.CPU.Check
	if currentCheck != desiredCheck {
		return true, nil
	}

	return false, nil
}

// pcieRootPortTargetRe matches auto-generated <target chassis='N' port='0xNN'/>
// elements that libvirt adds for pcie-root-port controllers on q35/PCIe domains.
var pcieRootPortTargetRe = regexp.MustCompile(`<target chassis='(\d+)' port='([^']+)'/>`)

// disableRootPortHotplug adds hotplug='off' to every auto-generated pcie-root-port
// controller's <target> element.
//
// QEMU/libvirt packages installed 2026-08-06 on the itx hypervisors introduced an
// intermittent ACPI PCIe-hotplug power-sequencing race: during guest boot, the D3cold
// -> D0 power transition for a hotplug-managed root port randomly fails ("device
// inaccessible"), and the virtio-pci device behind it never binds. When the affected
// port happens to carry the network interface, the guest boots with no working NIC.
// None of these VMs ever hot-add devices, so disabling ACPI hotplug on the
// libvirt-auto-generated root ports removes the race entirely. Root-caused and
// verified (4/4 reproducible before/after tests) 2026-08-19.
func disableRootPortHotplug(domainXML string) string {
	return pcieRootPortTargetRe.ReplaceAllString(domainXML, `<target chassis='$1' port='$2' hotplug='off'/>`)
}

// redefineWithHotplugDisabled re-fetches the XML libvirt generated for domain
// (which now includes its auto-allocated pcie-root-port controllers), patches out
// ACPI hotplug on those controllers, and redefines the domain with the patched XML.
// Must be called after DomainDefineXML and before DomainCreate, since the
// auto-generated controllers only exist once the domain has been defined.
func (c *external) redefineWithHotplugDisabled(domain *libvirt.Domain) (*libvirt.Domain, error) {
	currentXML, err := c.client.DomainGetXMLDesc(domain, 0)
	if err != nil {
		return nil, errors.Wrap(err, "cannot get domain XML to patch pcie-root-port hotplug")
	}

	patchedXML := disableRootPortHotplug(currentXML)
	if patchedXML == currentXML {
		return domain, nil
	}

	patchedDomain, err := c.client.DomainDefineXML(patchedXML)
	if err != nil {
		return nil, errors.Wrap(err, "cannot redefine domain with pcie-root-port hotplug disabled")
	}

	return patchedDomain, nil
}

func (c *external) Create(ctx context.Context, mg resource.Managed) (managed.ExternalCreation, error) {
	cr, ok := mg.(*v1beta1.Domain)
	if !ok {
		return managed.ExternalCreation{}, errors.New("managed resource is not a Domain custom resource")
	}

	cr.Status.SetConditions(xpv1.Creating())

	xml, err := c.generateDomainXML(ctx, cr)
	if err != nil {
		return managed.ExternalCreation{}, errors.Wrap(err, "failed to generate domain XML")
	}

	domain, err := c.client.DomainDefineXML(xml)
	if err != nil {
		return managed.ExternalCreation{}, errors.Wrap(err, "cannot define domain")
	}

	domain, err = c.redefineWithHotplugDisabled(domain)
	if err != nil {
		return managed.ExternalCreation{}, err
	}

	// Start domain if running is true (default)
	running := cr.Spec.ForProvider.Running == nil || *cr.Spec.ForProvider.Running
	if running {
		if err := c.client.DomainCreate(domain); err != nil {
			return managed.ExternalCreation{}, errors.Wrap(err, "cannot start domain")
		}
	}

	// Set autostart if specified
	if cr.Spec.ForProvider.Autostart != nil && *cr.Spec.ForProvider.Autostart {
		if err := c.client.DomainSetAutostart(domain, 1); err != nil {
			return managed.ExternalCreation{}, errors.Wrap(err, "cannot set autostart")
		}
	}

	uuid, err := domain.GetUUIDString()
	if err != nil {
		return managed.ExternalCreation{}, err
	}
	cr.Status.AtProvider.UUID = uuid

	return managed.ExternalCreation{}, nil
}

func (c *external) Update(ctx context.Context, mg resource.Managed) (managed.ExternalUpdate, error) {
	cr, ok := mg.(*v1beta1.Domain)
	if !ok {
		return managed.ExternalUpdate{}, errors.New("managed resource is not a Domain custom resource")
	}

	// Lookup existing domain
	domain, err := c.client.DomainLookupByName(cr.Spec.ForProvider.Name)
	if err != nil {
		return managed.ExternalUpdate{}, errors.Wrap(err, "cannot find domain")
	}

	// Get current state
	state, _, err := domain.GetState()
	if err != nil {
		return managed.ExternalUpdate{}, err
	}

	domainState := state

	// Get current XML to check disk count
	currentXML, err := domain.GetXMLDesc(0)
	if err != nil {
		return managed.ExternalUpdate{}, errors.Wrap(err, "cannot get current domain XML")
	}

	// Parse disks from current XML
	currentDisks, err := c.parseDisksFromXML(currentXML)
	if err != nil {
		c.logger.Info("Failed to parse disks from current XML", "error", err)
		currentDisks = nil
	}

	// Check if CR expects disks but domain has none
	crHasDisks := len(cr.Spec.ForProvider.Disk) > 0
	for _, d := range cr.Spec.ForProvider.Disk {
		if d.VolumeRef != nil && d.VolumeRef.Name != "" {
			crHasDisks = true
			break
		}
		if d.File != "" {
			crHasDisks = true
			break
		}
	}

	needsDiskFix := domainState == libvirt.DOMAIN_RUNNING && len(currentDisks) == 0 && crHasDisks

	if needsDiskFix {
		c.logger.Info("Fixing zombie domain: destroying and recreating with correct disk configuration", "domain", cr.Name)

		// Destroy the running domain
		if err := c.client.DomainDestroy(domain); err != nil {
			return managed.ExternalUpdate{}, errors.Wrap(err, "cannot destroy domain for disk fix")
		}

		// Undefine the domain
		if err := c.undefineDomain(domain, cr.Name); err != nil {
			return managed.ExternalUpdate{}, errors.Wrap(err, "cannot undefine domain for disk fix")
		}

		// Generate new domain XML with disks properly resolved
		newXML, err := c.generateDomainXML(ctx, cr)
		if err != nil {
			return managed.ExternalUpdate{}, errors.Wrap(err, "failed to generate domain XML with disks")
		}

		// Define the new domain
		newDomain, err := c.client.DomainDefineXML(newXML)
		if err != nil {
			return managed.ExternalUpdate{}, errors.Wrap(err, "cannot redefine domain with disks")
		}

		newDomain, err = c.redefineWithHotplugDisabled(newDomain)
		if err != nil {
			return managed.ExternalUpdate{}, err
		}

		// Start domain if it should be running
		running := cr.Spec.ForProvider.Running == nil || *cr.Spec.ForProvider.Running
		if running {
			if err := c.client.DomainCreate(newDomain); err != nil {
				return managed.ExternalUpdate{}, errors.Wrap(err, "cannot start domain after disk fix")
			}
		}

		// Set autostart if specified
		if cr.Spec.ForProvider.Autostart != nil && *cr.Spec.ForProvider.Autostart {
			if err := c.client.DomainSetAutostart(newDomain, 1); err != nil {
				return managed.ExternalUpdate{}, errors.Wrap(err, "cannot set autostart after disk fix")
			}
		}

		c.logger.Info("Successfully fixed zombie domain by recreating with disks", "domain", cr.Name)
		return managed.ExternalUpdate{}, nil
	}

	// Check if CPU configuration has changed
	cpuChanged, err := c.hasCPUChanged(currentXML, cr.Spec.ForProvider.CPU)
	if err != nil {
		c.logger.Info("Failed to check CPU changes", "error", err)
		// Continue anyway, as this is not critical
	}

	if cpuChanged {
		c.logger.Info("CPU configuration changed: destroying and recreating domain", "domain", cr.Name)

		// Destroy the running domain
		if err := c.client.DomainDestroy(domain); err != nil {
			return managed.ExternalUpdate{}, errors.Wrap(err, "cannot destroy domain for CPU update")
		}

		// Undefine the domain
		if err := c.undefineDomain(domain, cr.Name); err != nil {
			return managed.ExternalUpdate{}, errors.Wrap(err, "cannot undefine domain for CPU update")
		}

		// Generate new domain XML with updated CPU
		newXML, err := c.generateDomainXML(ctx, cr)
		if err != nil {
			return managed.ExternalUpdate{}, errors.Wrap(err, "failed to generate domain XML with updated CPU")
		}

		// Define the new domain
		newDomain, err := c.client.DomainDefineXML(newXML)
		if err != nil {
			return managed.ExternalUpdate{}, errors.Wrap(err, "cannot redefine domain with updated CPU")
		}

		newDomain, err = c.redefineWithHotplugDisabled(newDomain)
		if err != nil {
			return managed.ExternalUpdate{}, err
		}

		// Start domain if it should be running
		running := cr.Spec.ForProvider.Running == nil || *cr.Spec.ForProvider.Running
		if running {
			if err := c.client.DomainCreate(newDomain); err != nil {
				return managed.ExternalUpdate{}, errors.Wrap(err, "cannot start domain after CPU update")
			}
		}

		// Set autostart if specified
		if cr.Spec.ForProvider.Autostart != nil && *cr.Spec.ForProvider.Autostart {
			if err := c.client.DomainSetAutostart(newDomain, 1); err != nil {
				return managed.ExternalUpdate{}, errors.Wrap(err, "cannot set autostart after CPU update")
			}
		}

		c.logger.Info("Successfully updated CPU configuration", "domain", cr.Name)
		return managed.ExternalUpdate{}, nil
	}

	// Handle running state (normal update path)
	running := cr.Spec.ForProvider.Running == nil || *cr.Spec.ForProvider.Running
	isRunning := state == libvirt.DOMAIN_RUNNING

	if running && !isRunning {
		if err := c.client.DomainCreate(domain); err != nil {
			return managed.ExternalUpdate{}, errors.Wrap(err, "cannot start domain")
		}
	} else if !running && isRunning {
		if err := c.client.DomainShutdown(domain); err != nil {
			return managed.ExternalUpdate{}, errors.Wrap(err, "cannot shutdown domain")
		}
	}

	// Update autostart
	autostart := cr.Spec.ForProvider.Autostart != nil && *cr.Spec.ForProvider.Autostart
	if err := c.client.DomainSetAutostart(domain, boolToInt(autostart)); err != nil {
		return managed.ExternalUpdate{}, errors.Wrap(err, "cannot set autostart")
	}

	return managed.ExternalUpdate{}, nil
}

func (c *external) Delete(ctx context.Context, mg resource.Managed) (managed.ExternalDelete, error) {
	cr, ok := mg.(*v1beta1.Domain)
	if !ok {
		return managed.ExternalDelete{}, errors.New("managed resource is not a Domain custom resource")
	}

	cr.Status.SetConditions(xpv1.Deleting())

	domain, err := c.client.DomainLookupByName(cr.Spec.ForProvider.Name)
	if err != nil {
		if clients.IsNotFound(err) {
			return managed.ExternalDelete{}, nil
		}
		return managed.ExternalDelete{}, errors.Wrap(err, "cannot find domain")
	}

	// Get domain state
	state, _, err := domain.GetState()
	if err != nil {
		return managed.ExternalDelete{}, err
	}

	c.logger.Info("Deleting domain", "name", cr.Spec.ForProvider.Name, "state", formatDomainState(state))

	// Stop domain if running
	if state == libvirt.DOMAIN_RUNNING {
		c.logger.Info("Destroying running domain", "name", cr.Spec.ForProvider.Name)
		if err := c.client.DomainDestroy(domain); err != nil {
			return managed.ExternalDelete{}, errors.Wrap(err, "cannot destroy domain")
		}
	}

	// Undefine domain - this releases all references to volumes and other resources
	c.logger.Info("Undefining domain", "name", cr.Spec.ForProvider.Name)
	if err := c.undefineDomain(domain, cr.Spec.ForProvider.Name); err != nil {
		return managed.ExternalDelete{}, errors.Wrap(err, "cannot undefine domain")
	}

	c.logger.Info("Successfully deleted domain", "name", cr.Spec.ForProvider.Name)
	return managed.ExternalDelete{}, nil
}

func (c *external) Disconnect(_ context.Context) error {
	return c.client.Close()
}

// generateDomainXML creates libvirt domain XML definition
func (c *external) generateDomainXML(ctx context.Context, cr *v1beta1.Domain) (string, error) {
	params := cr.Spec.ForProvider

	domainType := "kvm"
	if params.Type != "" {
		domainType = params.Type
	}

	arch := "x86_64"
	if params.Arch != "" {
		arch = params.Arch
	}

	xml := fmt.Sprintf(`<domain type='%s'>
  <name>%s</name>
  <memory unit='bytes'>%d</memory>
  <currentMemory unit='bytes'>%d</currentMemory>
  <vcpu placement='static'>%d</vcpu>
  <os>
    <type arch='%s'`,
		domainType,
		params.Name,
		params.Memory,
		params.Memory,
		params.Vcpu,
		arch)

	// Add machine type if specified
	if params.Machine != "" {
		xml += fmt.Sprintf(` machine='%s'`, params.Machine)
	}

	xml += `>hvm</type>`

	// Add boot devices if specified
	if len(params.Boot) > 0 {
		for _, bootDev := range params.Boot {
			xml += fmt.Sprintf(`
    <boot dev='%s'/>`, bootDev)
		}
	}

	xml += `
  </os>`

	// Add CPU configuration if specified
	if params.CPU != nil {
		cpuMode := params.CPU.Mode
		if cpuMode == "" {
			cpuMode = "custom"
		}
		cpuModel := params.CPU.Model
		if cpuModel == "" {
			cpuModel = "EPYC"
		}
		cpuCheck := params.CPU.Check
		if cpuCheck == "" {
			cpuCheck = "none"
		}

		if cpuMode == "host-passthrough" {
			xml += fmt.Sprintf(`
  <cpu mode='%s'/>`, cpuMode)
		} else {
			xml += fmt.Sprintf(`
  <cpu mode='%s' match='exact' check='%s'>
    <model fallback='forbid'>%s</model>
  </cpu>`, cpuMode, cpuCheck, cpuModel)
		}
	} else {
		// Default CPU configuration for x86-64-v2 support
		xml += `
  <cpu mode='custom' match='exact' check='none'>
    <model fallback='forbid'>EPYC</model>
  </cpu>`
	}

	xml += `
  <devices>`

	// Add emulator
	xml += "\n    <emulator>/usr/bin/qemu-system-" + arch + "</emulator>"

	// Add disks
	for i, disk := range params.Disk {
		device := "vda"
		if disk.Device != "" {
			device = disk.Device
		} else if i > 0 {
			device = fmt.Sprintf("vd%c", 'a'+rune(i))
		}

		bus := "virtio"
		if disk.Bus != "" {
			bus = disk.Bus
		}

		source, err := c.resolveDiskSource(ctx, disk, cr.Namespace)
		if err != nil {
			return "", errors.Wrapf(err, "failed to resolve disk source for device %s", device)
		}

		if source != "" {
			bootOrder := ""
			if disk.BootOrder != nil {
				bootOrder = fmt.Sprintf(` boot='%d'`, *disk.BootOrder)
			}

			wwn := ""
			if disk.WWN != "" {
				wwn = fmt.Sprintf(`
      <wwn>%s</wwn>`, disk.WWN)
			}

			deviceType := "disk"
			if disk.Type == "cdrom" {
				deviceType = "cdrom"
			}

			diskType := "file"
			sourceType := "file"
			if strings.HasPrefix(source, "/dev/") {
				diskType = "block"
				sourceType = "dev"
			}

			xml += fmt.Sprintf(`
    <disk type='%s' device='%s'%s>
      <driver name='qemu' type='raw'/>
      <source %s='%s'/>
      <target dev='%s' bus='%s'/>%s
    </disk>`, diskType, deviceType, bootOrder, sourceType, source, device, bus, wwn)
		}
	}

	// Add network interfaces
	for _, ni := range params.NetworkInterface {
		network := ni.NetworkName
		mac := ""
		model := "virtio"

		if ni.Model != "" {
			model = ni.Model
		}

		if ni.Mac != "" {
			mac = fmt.Sprintf(`<mac address='%s'/>`, ni.Mac)
		}

		if network != "" {
			waitLease := ""
			if ni.WaitForLease {
				waitLease = ` waitForLease='yes'`
			}

			vlan := ""
			if ni.Vlan != nil {
				nativeMode := ""
				if ni.Vlan.NativeMode != "" {
					nativeMode = fmt.Sprintf(` nativeMode='%s'`, ni.Vlan.NativeMode)
				}
				vlan = fmt.Sprintf(`
      <vlan>
        <tag id='%d'%s/>
      </vlan>`, ni.Vlan.ID, nativeMode)
			}

			xml += fmt.Sprintf(`
    <interface type='network'>
      %s
      <source network='%s'%s/>
      <model type='%s'/>%s
    </interface>`, mac, network, waitLease, model, vlan)
		}
	}

	// Add console
	if len(params.Console) > 0 {
		for _, c := range params.Console {
			cType := "pty"
			if c.Type != "" {
				cType = c.Type
			}
			target := `<target type='virtio'/>`
			if c.Target != "" {
				target = fmt.Sprintf(`<target type='%s'/>`, c.Target)
			}
			xml += fmt.Sprintf(`
    <console type='%s'>
      %s
    </console>`, cType, target)
		}
	} else {
		xml += `
    <console type='pty'>
      <target type='virtio'/>
    </console>`
	}

	// Add graphics
	if len(params.Graphics) > 0 {
		for _, g := range params.Graphics {
			gType := "vnc"
			if g.Type != "" {
				gType = g.Type
			}

			port := ""
			if g.Port != nil {
				port = fmt.Sprintf(` port='%d'`, *g.Port)
			} else if g.Autoport {
				port = ` port='-1' autoport='yes'`
			}

			listen := ""
			if g.Listen != "" {
				listen = fmt.Sprintf(` listen='%s'`, g.Listen)
			} else if g.ListenAddress != "" {
				listen = fmt.Sprintf(` listen='%s'`, g.ListenAddress)
			}

			xml += fmt.Sprintf(`
    <graphics type='%s'%s%s/>`, gType, port, listen)
		}
	} else {
		xml += `
    <graphics type='vnc' port='-1' autoport='yes'/>`
	}

	xml += `
  </devices>
</domain>`

	return xml, nil
}

// formatDomainState returns human-readable domain state
func formatDomainState(state libvirt.DomainState) string {
	switch state {
	case libvirt.DOMAIN_NOSTATE:
		return "nostate"
	case libvirt.DOMAIN_RUNNING:
		return "running"
	case libvirt.DOMAIN_BLOCKED:
		return "blocked"
	case libvirt.DOMAIN_PAUSED:
		return "paused"
	case libvirt.DOMAIN_SHUTDOWN:
		return "shutdown"
	case libvirt.DOMAIN_SHUTOFF:
		return "shutoff"
	case libvirt.DOMAIN_CRASHED:
		return "crashed"
	case libvirt.DOMAIN_PMSUSPENDED:
		return "pmsuspended"
	default:
		return "unknown"
	}
}

// boolToInt converts boolean to libvirt int (0 or 1)
func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
