//go:build windows

package main

import (
	"errors"

	"golang.org/x/sys/windows/registry"

	"offline.management/diskimager/internal/goldsrc"
)

// setupState reports where Windows is in setup (goldsrc.Setup*, "" if it
// cannot be told) and what the PC is joined to (goldsrc.Join*, "" if
// unknown). A PC in Audit Mode, before OOBE, joined to nothing, can be
// captured as a gold source.
func setupState() (setup, joined string) {
	var image string
	if k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SOFTWARE\Microsoft\Windows\CurrentVersion\Setup\State`, registry.QUERY_VALUE); err == nil {
		image, _, _ = k.GetStringValue("ImageState")
		k.Close()
	}
	var audit, oobe bool
	if k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SYSTEM\Setup`, registry.QUERY_VALUE); err == nil {
		a, _, _ := k.GetIntegerValue("AuditInProgress")
		o, _, _ := k.GetIntegerValue("OOBEInProgress")
		audit, oobe = a == 1, o == 1
		k.Close()
	}
	return goldsrc.Classify(image, audit, oobe), joinState()
}

// joinState: Entra ID (a JoinInfo entry), an Active Directory domain, or none.
func joinState() string {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Control\CloudDomainJoin\JoinInfo`, registry.ENUMERATE_SUB_KEYS)
	switch {
	case err == nil:
		names, err := k.ReadSubKeyNames(-1)
		k.Close()
		if err != nil {
			return ""
		}
		if len(names) > 0 {
			return goldsrc.JoinEntra
		}
	case !errors.Is(err, registry.ErrNotExist):
		return ""
	}
	if domainJoined() {
		return goldsrc.JoinDomain
	}
	return goldsrc.JoinNone
}
