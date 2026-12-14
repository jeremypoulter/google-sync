package drivesync

import (
	"cmp"
	"slices"

	"google.golang.org/api/drive/v3"
)

func sortFolders(fs []*drive.File, depth map[string]int) {
	slices.SortFunc(fs, func(a, b *drive.File) int {
		return cmp.Or(
			cmp.Compare(depth[a.Id], depth[b.Id]),
			cmp.Compare(a.Name, b.Name),
			cmp.Compare(a.Id, b.Id),
		)
	})
}
