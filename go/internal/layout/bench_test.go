package layout

import (
	"fmt"
	"testing"

	"mexporter/internal/mailapi"
)

func BenchmarkSanitizeName(b *testing.B) {
	const name = "Очень длинное имя папки — копия 2026 📎 (входящие/исходящие)"
	b.ReportAllocs()
	for b.Loop() {
		SanitizeName(name, 80)
	}
}

func BenchmarkSanitizeNameClean(b *testing.B) {
	const name = "Re: Quarterly report Q4 2026 final version"
	b.ReportAllocs()
	for b.Loop() {
		SanitizeName(name, 80)
	}
}

func BenchmarkSafeFilenameLimit(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		SafeFilenameLimit(1_700_000_000, "Re: Quarterly report — Q4 2026 (final)", "deadbeef-1234-5678-9abc-def012345678", 200)
	}
}

func BenchmarkBuildTree(b *testing.B) {
	folders := make([]mailapi.Folder, 0, 201)
	folders = append(folders, mailapi.Folder{ID: "0", Name: "Inbox"})
	for i := 0; i < 200; i++ {
		folders = append(folders, mailapi.Folder{
			ID:     mailapi.ID(fmt.Sprintf("%d", i+1)),
			Name:   fmt.Sprintf("Folder %d", i),
			Parent: "0",
		})
	}
	b.ReportAllocs()
	for b.Loop() {
		BuildTree(folders)
	}
}
