// © Broadcom. All Rights Reserved.
// The term “Broadcom” refers to Broadcom Inc. and/or its subsidiaries.
// SPDX-License-Identifier: Apache-2.0

package kubevirtmachine

import (
	"fmt"
	"strconv"
	"strings"
)

// renderNetworkData renders cloud-init network-config v2 for the intent.
//
// Every interface is matched by the MAC the provider sets on it, because NIC
// enumeration order inside a guest is not something the provider controls.
// set-name is never used, so the guest keeps its own interface names. Output
// is built by hand rather than marshaled so that it is byte-stable: the same
// intent always renders the same document, which keeps SSA quiet.
func renderNetworkData(in *intent) string {
	var b strings.Builder
	b.WriteString("version: 2\nethernets:\n")
	for i, ii := range in.Interfaces {
		fmt.Fprintf(&b, "  %s:\n", ii.Name)
		fmt.Fprintf(&b, "    match:\n      macaddress: %q\n", ii.MAC)
		fmt.Fprintf(&b, "    dhcp4: %t\n", ii.DHCP4)
		if ii.DHCP6 {
			b.WriteString("    dhcp6: true\n")
		}
		if len(ii.Addresses) > 0 {
			b.WriteString("    addresses:\n")
			for _, a := range ii.Addresses {
				fmt.Fprintf(&b, "      - %q\n", a)
			}
		}
		if ii.Gateway4 != "" || ii.Gateway6 != "" {
			b.WriteString("    routes:\n")
			metric := strconv.Itoa(100 + i)
			for _, gw := range []string{ii.Gateway4, ii.Gateway6} {
				if gw == "" {
					continue
				}
				to := "0.0.0.0/0"
				if strings.Contains(gw, ":") {
					to = "::/0"
				}
				fmt.Fprintf(&b, "      - to: %q\n        via: %q\n        metric: %s\n", to, gw, metric)
			}
		}
		if len(in.Nameservers) > 0 || len(in.SearchDomains) > 0 {
			b.WriteString("    nameservers:\n")
			if len(in.Nameservers) > 0 {
				b.WriteString("      addresses:\n")
				for _, ns := range in.Nameservers {
					fmt.Fprintf(&b, "        - %q\n", ns)
				}
			}
			if len(in.SearchDomains) > 0 {
				b.WriteString("      search:\n")
				for _, sd := range in.SearchDomains {
					fmt.Fprintf(&b, "        - %q\n", sd)
				}
			}
		}
	}
	return b.String()
}

// emptyCloudConfig is written when nothing else needs user-data. KubeVirt
// rejects a cloud-init volume with neither user-data nor network-data, and
// the volume is always attached because the host name and SSH keys travel in
// its meta-data.
const emptyCloudConfig = "#cloud-config\n{}\n"

// renderUserData returns the user-data document: the user's own, verbatim,
// when supplied; otherwise a minimal cloud-config carrying the FQDN when one
// is needed; otherwise an empty cloud-config.
func renderUserData(in *intent, user []byte) []byte {
	if in.UserData != nil {
		return user
	}
	if in.RenderUserData && in.FQDN != "" {
		return []byte(fmt.Sprintf("#cloud-config\nhostname: %q\nfqdn: %q\n"+
			"prefer_fqdn_over_hostname: true\nmanage_etc_hosts: true\n", in.HostName, in.FQDN))
	}
	return []byte(emptyCloudConfig)
}

// cloudInitData is the derived Secret's content.
func cloudInitData(in *intent, userData, networkData []byte) map[string][]byte {
	data := map[string][]byte{"userdata": renderUserData(in, userData)}
	switch {
	case in.NetworkData != nil:
		data["networkdata"] = networkData
	case in.RenderNetwork:
		data["networkdata"] = []byte(renderNetworkData(in))
	}
	return data
}

// sshData is the derived SSH Secret's content: one key per public key.
func sshData(keys []string) map[string][]byte {
	data := make(map[string][]byte, len(keys))
	for i, k := range keys {
		data["key-"+strconv.Itoa(i)] = []byte(strings.TrimSpace(k))
	}
	return data
}
