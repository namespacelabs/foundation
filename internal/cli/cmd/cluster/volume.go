// Copyright 2022 Namespace Labs Inc; All rights reserved.
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package cluster

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/spf13/cobra"
	"golang.org/x/exp/maps"
	"google.golang.org/protobuf/encoding/protojson"
	"namespacelabs.dev/foundation/internal/cli/fncobra"
	"namespacelabs.dev/foundation/internal/console"
	"namespacelabs.dev/foundation/internal/console/tui"
	"namespacelabs.dev/foundation/internal/fnapi"
	"namespacelabs.dev/foundation/internal/fnerrors"
	"namespacelabs.dev/foundation/internal/providers/nscloud/api"
	"namespacelabs.dev/integrations/api/compute"
	computev1beta "namespacelabs.dev/integrations/proto/namespace/cloud/compute/v1beta"
	stdlib "namespacelabs.dev/integrations/proto/namespace/stdlib"
)

func NewVolumeCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "volume",
		Short: "Volume-related activities.",
	}

	cmd.AddCommand(newListVolumesCmd())
	cmd.AddCommand(newReleaseVolumesCmd())

	return cmd
}

const (
	tagColKey      = "tag"
	siteColKey     = "site"
	sizeColKey     = "size"
	attachedColKey = "attached_to"
	lastUsedColKey = "last_used"
)

func newListVolumesCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "list",
		Short: "Lists the volumes for this workspace.",
		Args:  cobra.NoArgs,
	}

	output := cmd.Flags().StringP("output", "o", "plain", "One of plain or json.")
	persistencyKind := cmd.Flags().String("persistency_kind", "cache", "One of persistent or cache.")

	cmd.RunE = fncobra.RunE(func(ctx context.Context, args []string) error {
		switch *persistencyKind {
		case "persistent":
			return listPersistentVolumes(ctx, *output)
		case "cache":
		default:
			return fnerrors.Newf("unknown persistency kind %q; expected persistent or cache", *persistencyKind)
		}

		lst, err := api.ListVolumes(ctx, api.Methods)
		if err != nil {
			return err
		}

		type tagGroup struct {
			tag              string
			latestUnattached *api.Volume // unattached volume with highest LastAttachedAt
			sizeMb           uint32
			inUse            bool
			lastAttachedAt   *time.Time // highest LastAttachedAt across all volumes
		}

		groups := map[string]*tagGroup{}

		for _, vol := range lst.Volume {
			if vol == nil {
				continue
			}

			g, ok := groups[vol.Tag]
			if !ok {
				g = &tagGroup{tag: vol.Tag, sizeMb: vol.SizeMb}
				groups[vol.Tag] = g
			}

			if vol.AttachedTo != "" {
				g.inUse = true
			}

			if vol.LastAttachedAt != nil && (g.lastAttachedAt == nil || vol.LastAttachedAt.After(*g.lastAttachedAt)) {
				g.lastAttachedAt = vol.LastAttachedAt
			}

			if vol.AttachedTo == "" {
				if g.latestUnattached == nil || (vol.LastAttachedAt != nil && (g.latestUnattached.LastAttachedAt == nil || vol.LastAttachedAt.After(*g.latestUnattached.LastAttachedAt))) {
					g.latestUnattached = vol
				}
			}
		}

		tags := maps.Values(groups)
		sort.Slice(tags, func(i, j int) bool {
			if tags[i].inUse != tags[j].inUse {
				return tags[i].inUse
			}
			if tags[i].lastAttachedAt == nil {
				return false
			}
			if tags[j].lastAttachedAt == nil {
				return true
			}
			return tags[i].lastAttachedAt.After(*tags[j].lastAttachedAt)
		})

		if *output == "json" {
			type volumeJSON struct {
				Tag            string     `json:"tag"`
				UsedMb         *uint32    `json:"used_mb,omitempty"`
				SizeMb         uint32     `json:"size_mb"`
				LastAttachedAt *time.Time `json:"last_attached_at,omitempty"`
			}

			entries := make([]volumeJSON, 0, len(tags))
			for _, g := range tags {
				e := volumeJSON{
					Tag:            g.tag,
					SizeMb:         g.sizeMb,
					LastAttachedAt: g.lastAttachedAt,
				}
				if g.latestUnattached != nil {
					e.UsedMb = &g.latestUnattached.UsedMb
				}
				entries = append(entries, e)
			}

			stdout := console.Stdout(ctx)
			enc := json.NewEncoder(stdout)
			enc.SetIndent("", "  ")
			if err := enc.Encode(entries); err != nil {
				return fnerrors.InternalError("failed to encode volume list as JSON output: %w", err)
			}
			return nil
		}

		cols := []tui.Column{
			{Key: tagColKey, Title: "Tag", MinWidth: 5, MaxWidth: 70},
			{Key: sizeColKey, Title: "Size (Used / Total)", MinWidth: 20, MaxWidth: 30},
			{Key: lastUsedColKey, Title: "Last Used", MinWidth: 5, MaxWidth: 30},
		}

		type fmtTag struct {
			g           *tagGroup
			used, total string
		}

		formatted := make([]fmtTag, 0, len(tags))
		maxUsedLen, maxTotalLen := 0, 0
		for _, g := range tags {
			var used string
			if g.latestUnattached != nil {
				used = humanize.IBytes(uint64(g.latestUnattached.UsedMb) * 1024 * 1024)
			} else {
				used = "-"
			}
			total := fmt.Sprintf("%d GiB", g.sizeMb/1024)
			formatted = append(formatted, fmtTag{g: g, used: used, total: total})
			if len(used) > maxUsedLen {
				maxUsedLen = len(used)
			}
			if len(total) > maxTotalLen {
				maxTotalLen = len(total)
			}
		}

		rows := []tui.Row{}
		for _, f := range formatted {
			row := tui.Row{
				tagColKey:  f.g.tag,
				sizeColKey: fmt.Sprintf("%*s / %*s", maxUsedLen, f.used, maxTotalLen, f.total),
			}
			if f.g.inUse {
				row[lastUsedColKey] = "In use"
			} else if f.g.lastAttachedAt != nil {
				row[lastUsedColKey] = humanize.Time(*f.g.lastAttachedAt)
			}
			rows = append(rows, row)
		}

		return tui.StaticTable(ctx, cols, rows)
	})

	return cmd
}

func newReleaseVolumesCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "release",
		Short: "Release volumes for a provided tag.",
		Example: `nsc volume release build-cache
nsc volume release e2e-data --persistency_kind=persistent`,
		Args: cobra.MaximumNArgs(1),
	}

	volumeId := cmd.Flags().String("id", "", "If set, only release the volume with this ID.")
	persistencyKind := cmd.Flags().String("persistency_kind", "cache", "One of persistent or cache.")

	cmd.Flags().MarkHidden("id")

	cmd.RunE = fncobra.RunE(func(ctx context.Context, args []string) error {
		if len(args) > 0 && *volumeId != "" {
			return fnerrors.Newf("please provide either a volume tag or a volume id to release")
		}

		switch *persistencyKind {
		case "persistent":
			if *volumeId != "" {
				return fnerrors.Newf("--id is only supported for cache volumes")
			}
			if len(args) != 1 {
				return fnerrors.Newf("please provide exactly one volume tag to release")
			}
			return releasePersistentVolumes(ctx, args[0])
		case "cache":
		default:
			return fnerrors.Newf("unknown persistency kind %q; expected persistent or cache", *persistencyKind)
		}

		switch {
		case *volumeId != "":
			if err := api.DestroyVolume(ctx, api.Methods, *volumeId); err != nil {
				return err
			}

			fmt.Fprintf(console.Stdout(ctx), "Released volume %s.\n", *volumeId)

		case len(args) == 1:
			tag := args[0]
			if err := api.DestroyVolumeByTag(ctx, api.Methods, tag); err != nil {
				return err
			}

			fmt.Fprintf(console.Stdout(ctx), "Released volumes with tag %s.\n", tag)

		default:
			return fnerrors.Newf("please provide exactly one volume tag to release")
		}

		return nil
	})

	return cmd
}

func listPersistentVolumes(ctx context.Context, output string) error {
	token, err := fnapi.FetchToken(ctx)
	if err != nil {
		return err
	}

	client, err := compute.NewClient(ctx, token)
	if err != nil {
		return err
	}
	defer client.Close()

	response, err := client.Storage.ListPersistentVolumes(ctx, &computev1beta.ListPersistentVolumesRequest{})
	if err != nil {
		return err
	}

	volumes := response.GetVolumes()
	sort.Slice(volumes, func(i, j int) bool {
		attachedI := volumes[i].GetReleasedAt() == nil && volumes[i].GetAttachedTo() != ""
		attachedJ := volumes[j].GetReleasedAt() == nil && volumes[j].GetAttachedTo() != ""
		if attachedI != attachedJ {
			return attachedI
		}
		createdI := volumes[i].GetCreatedAt().AsTime()
		createdJ := volumes[j].GetCreatedAt().AsTime()
		if !createdI.Equal(createdJ) {
			return createdI.After(createdJ)
		}
		if volumes[i].GetTag() != volumes[j].GetTag() {
			return volumes[i].GetTag() < volumes[j].GetTag()
		}
		return volumes[i].GetSite() < volumes[j].GetSite()
	})

	stdout := console.Stdout(ctx)
	switch output {
	case "json":
		entries := make([]json.RawMessage, 0, len(volumes))
		for _, volume := range volumes {
			entry, err := protojson.MarshalOptions{UseProtoNames: true}.Marshal(volume)
			if err != nil {
				return fnerrors.InternalError("failed to encode persistent volume as JSON output: %w", err)
			}
			entries = append(entries, entry)
		}

		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(entries); err != nil {
			return fnerrors.InternalError("failed to encode persistent volume list as JSON output: %w", err)
		}
		return nil

	case "plain":
		cols := []tui.Column{
			{Key: tagColKey, Title: "Tag", MinWidth: 5, MaxWidth: 40},
			{Key: siteColKey, Title: "Site", MinWidth: 4, MaxWidth: 30},
			{Key: sizeColKey, Title: "Size", MinWidth: 6, MaxWidth: 15},
			{Key: attachedColKey, Title: "Attached To", MinWidth: 11, MaxWidth: 30},
			{Key: createdColKey, Title: "Created", MinWidth: 20, MaxWidth: 30},
		}

		rows := make([]tui.Row, 0, len(volumes))
		for _, volume := range volumes {
			attachedTo := ""
			if volume.GetReleasedAt() == nil {
				attachedTo = volume.GetAttachedTo()
			}
			createdAt := ""
			if volume.GetCreatedAt() != nil {
				createdAt = volume.GetCreatedAt().AsTime().Format(time.RFC3339)
			}
			rows = append(rows, tui.Row{
				tagColKey:      volume.GetTag(),
				siteColKey:     volume.GetSite(),
				sizeColKey:     humanize.IBytes(uint64(volume.GetSizeMb()) * humanize.MiByte),
				attachedColKey: attachedTo,
				createdColKey:  createdAt,
			})
		}

		return tui.StaticTable(ctx, cols, rows)

	default:
		return fnerrors.Newf("unknown output format %q; expected plain or json", output)
	}
}

func releasePersistentVolumes(ctx context.Context, tag string) error {
	token, err := fnapi.FetchToken(ctx)
	if err != nil {
		return err
	}

	client, err := compute.NewClient(ctx, token)
	if err != nil {
		return err
	}
	defer client.Close()

	_, err = client.Storage.DestroyPersistentVolumes(ctx, &computev1beta.DestroyPersistentVolumesRequest{
		Tag: &stdlib.StringMatcher{
			Values: []string{tag},
			Op:     stdlib.StringMatcher_IS_ANY_OF,
		},
	})
	if err != nil {
		return err
	}

	fmt.Fprintf(console.Stdout(ctx), "Released persistent volume %s.\n", tag)

	return nil
}
