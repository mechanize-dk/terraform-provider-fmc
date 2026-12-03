// Copyright © 2023 Cisco Systems, Inc. and its affiliates.
// SPDX-License-Identifier: MPL-2.0

// This file is part of the mechanize-dk fork of terraform-provider-fmc and
// has no upstream counterpart. See PATCHES.md "Patch 14".

package helpers

import (
	"fmt"

	"github.com/hashicorp/go-version"
)

// MinFMCVersion is the oldest FMC release this fork runs against. The whole
// provider refuses to configure on anything older: fmc_mze_access_rules moves
// rules with a bulk PUT carrying insertBefore/insertAfter, which FMC 7.6.1
// rejects ("Invalid query parameter for the PUT operation") and FMC 10.1.1
// accepts. Use fork release v2.8.100 or older for an older FMC.
const MinFMCVersion = "10.1.1"

var minFMCVersionParsed = version.Must(version.NewVersion(MinFMCVersion))

// CheckMinFMCVersion returns an error when the FMC version reported by the
// client is older than MinFMCVersion, or when it could not be determined.
// raw is the unparsed version string, used only in the message.
func CheckMinFMCVersion(parsed *version.Version, raw string) error {
	if parsed == nil {
		return fmt.Errorf(
			"could not determine the FMC version (reported: %q). This provider release requires FMC %s or newer; "+
				"use mechanize-dk/fmc v2.8.100 or older for other FMC versions",
			raw, MinFMCVersion)
	}
	if parsed.LessThan(minFMCVersionParsed) {
		return fmt.Errorf(
			"FMC version %s is not supported. This provider release requires FMC %s or newer; "+
				"use mechanize-dk/fmc v2.8.100 or older for an older FMC",
			raw, MinFMCVersion)
	}
	return nil
}
