// Copyright © 2023 Cisco Systems, Inc. and its affiliates.
// SPDX-License-Identifier: MPL-2.0

// This file is part of the mechanize-dk fork of terraform-provider-fmc and
// has no upstream counterpart. See PATCHES.md "Patch 14".

package helpers

import (
	"fmt"
	"sort"
	"strings"
)

// OrderMember is one rule of an ordered group (fmc_mze_access_rules).
type OrderMember struct {
	Key string
	// Rank is the configured order_rank: lower rank must sit higher up.
	Rank int64
	// Pos is the rule's current position (FMC ruleIndex). Only the relative
	// order of positions matters.
	Pos int64
	// Fixed marks a member that must not be moved, because moving a rule gives
	// it a new id and the plan promised that this member's id stays.
	Fixed bool
}

// OrderMoveSet returns the smallest set of members that must be moved so that
// the group sits in ascending rank order, together with the members that stay
// where they are (sorted by rank).
//
// The members that stay form the longest subsequence that is already in rank
// order by position (a longest increasing subsequence). Fixed members always
// stay; if two fixed members are themselves out of order no move set exists and
// an error naming them is returned.
//
// The result is deterministic for a given input.
func OrderMoveSet(members []OrderMember) (move []OrderMember, keep []OrderMember, err error) {
	byPos := make([]OrderMember, len(members))
	copy(byPos, members)
	sort.SliceStable(byPos, func(i, j int) bool {
		if byPos[i].Pos != byPos[j].Pos {
			return byPos[i].Pos < byPos[j].Pos
		}
		return byPos[i].Key < byPos[j].Key
	})

	// Fixed members must already be in rank order among themselves.
	var prevFixed *OrderMember
	for i := range byPos {
		if !byPos[i].Fixed {
			continue
		}
		if prevFixed != nil && prevFixed.Rank >= byPos[i].Rank {
			return nil, nil, fmt.Errorf("%q (rank %d) sits above %q (rank %d)",
				prevFixed.Key, prevFixed.Rank, byPos[i].Key, byPos[i].Rank)
		}
		prevFixed = &byPos[i]
	}

	// Longest increasing (by rank) subsequence over position order that
	// contains every fixed member. best[i] is the length of the longest valid
	// subsequence ending at i; a subsequence may not skip a fixed member.
	n := len(byPos)
	best := make([]int, n)
	prev := make([]int, n)
	lastFixedBefore := make([]int, n) // index of the nearest fixed member before i, or -1
	last := -1
	for i := 0; i < n; i++ {
		lastFixedBefore[i] = last
		if byPos[i].Fixed {
			last = i
		}
	}
	for i := 0; i < n; i++ {
		best[i], prev[i] = 0, -1
		lf := lastFixedBefore[i]
		if lf == -1 {
			best[i] = 1 // may start the subsequence
		}
		for j := 0; j < i; j++ {
			if best[j] == 0 || j < lf || byPos[j].Rank >= byPos[i].Rank {
				continue // j unreachable, would skip a fixed member, or not increasing
			}
			if best[j]+1 > best[i] {
				best[i], prev[i] = best[j]+1, j
			}
		}
	}
	end := -1
	for i := 0; i < n; i++ {
		if best[i] == 0 || i < last {
			continue // the subsequence must reach the last fixed member
		}
		if end == -1 || best[i] > best[end] {
			end = i
		}
	}
	kept := make(map[string]bool, n)
	for i := end; i >= 0; i = prev[i] {
		kept[byPos[i].Key] = true
	}

	for _, m := range byPos {
		if kept[m.Key] {
			keep = append(keep, m)
		} else {
			move = append(move, m)
		}
	}
	sort.SliceStable(keep, func(i, j int) bool { return keep[i].Rank < keep[j].Rank })
	sort.SliceStable(move, func(i, j int) bool { return move[i].Rank < move[j].Rank })
	return move, keep, nil
}

// OrderAnchor picks where a member with the given rank goes relative to the
// members that are already in place (sorted by rank, as returned by
// OrderMoveSet): directly before the member with the next higher rank, or, when
// there is none, directly after the member with the next lower rank.
// ok is false when placed is empty.
func OrderAnchor(placed []OrderMember, rank int64) (anchor OrderMember, before bool, ok bool) {
	if len(placed) == 0 {
		return OrderMember{}, false, false
	}
	for _, p := range placed {
		if p.Rank > rank {
			return p, true, true
		}
	}
	return placed[len(placed)-1], false, true
}

// OrderInsert adds m to placed, keeping it sorted by rank.
func OrderInsert(placed []OrderMember, m OrderMember) []OrderMember {
	i := sort.Search(len(placed), func(i int) bool { return placed[i].Rank > m.Rank })
	placed = append(placed, OrderMember{})
	copy(placed[i+1:], placed[i:])
	placed[i] = m
	return placed
}

// OrderDescribe renders members as `key (rank N)` for messages.
func OrderDescribe(members []OrderMember) string {
	parts := make([]string, len(members))
	for i, m := range members {
		parts[i] = fmt.Sprintf("%q (rank %d)", m.Key, m.Rank)
	}
	return strings.Join(parts, ", ")
}
