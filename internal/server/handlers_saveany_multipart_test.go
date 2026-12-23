package server

import (
	"testing"

	"github.com/gakiyukr/omniarchive/internal/tasks"
)

func TestGroupExternalItemsForSplitKeepsMultipartVolumesTogether(t *testing.T) {
	items := []tasks.ExternalItem{
		{URL: "https://www.mediafire.com/file/k1/Album+A.part1.rar/file"},
		{URL: "https://www.mediafire.com/file/k2/AlbumB.7z.001/file", FileName: "AlbumB.7z.001"},
		{URL: "https://www.mediafire.com/file/k3/Album%20A.part2.rar/file"},
		{URL: "https://www.mediafire.com/file/k4/AlbumB.7z.002/file", FileName: "AlbumB.7z.002"},
		{URL: "https://example.com/single.mp4", FileName: "single.mp4"},
	}

	groups := groupExternalItemsForSplit(items)
	if len(groups) != 3 {
		t.Fatalf("應聚合成 3 組任務（Album A 分卷組、AlbumB 分卷組、single.mp4），得 %d 組", len(groups))
	}
	if len(groups[0]) != 2 || inferExternalItemFileName(groups[0][0]) != "Album A.part1.rar" || inferExternalItemFileName(groups[0][1]) != "Album A.part2.rar" {
		t.Fatalf("第 1 組應含 Album A 全部 2 卷（'+' 與 '%%20' 歸一為空白），得 %+v", groups[0])
	}
	if len(groups[1]) != 2 || groups[1][0].FileName != "AlbumB.7z.001" || groups[1][1].FileName != "AlbumB.7z.002" {
		t.Fatalf("第 2 組應含 AlbumB 全部 2 卷，得 %+v", groups[1])
	}
	if len(groups[2]) != 1 || groups[2][0].FileName != "single.mp4" {
		t.Fatalf("第 3 組應為 single.mp4，得 %+v", groups[2])
	}
}
