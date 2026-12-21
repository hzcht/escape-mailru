package exporter

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"mexporter/internal/journal"
	"mexporter/internal/layout"
	"mexporter/internal/mailapi"
)

func TestAuditReportsCompleteBackup(t *testing.T) {
	account := t.TempDir()
	j, err := journal.Open(account, "user")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = j.Close() }()
	f := twoMessages()
	nodes := []*layout.Node{node("0", "Inbox", 2)}
	if _, err := New(f, j, Options{AccountDir: account, Workers: 2, PageSize: 2}).Run(context.Background(), nodes); err != nil {
		t.Fatal(err)
	}
	rep, err := New(f, j, Options{AccountDir: account, Workers: 2, PageSize: 2}).Audit(context.Background(), nodes)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Server != 2 || rep.Present != 2 || rep.Missing != 0 || rep.Failed != 0 || !rep.Complete {
		t.Fatalf("report = %+v", rep)
	}
	if len(rep.Folders) != 1 || rep.Folders[0].Path != "Inbox" || rep.Folders[0].Server != 2 {
		t.Fatalf("folders = %+v", rep.Folders)
	}
}

func TestAuditFindsMissingFailedAndSizeMismatch(t *testing.T) {
	account := t.TempDir()
	j, err := journal.Open(account, "user")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = j.Close() }()
	data := []byte(validEml)
	if err := os.MkdirAll(filepath.Join(account, "Inbox"), 0o750); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(account, "Inbox", "m1.eml")
	if err := os.WriteFile(dest, data, 0o644); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := j.Record(ctx, journal.Entry{
		Folder: "Inbox", FolderID: "0", MessageID: "m1", Status: journal.StatusDownloaded,
		Dest: "Inbox/m1.eml", Size: int64(len(data)),
	}); err != nil {
		t.Fatal(err)
	}
	if err := j.Record(ctx, journal.Entry{
		Folder: "Inbox", FolderID: "0", MessageID: "m2", Status: journal.StatusFailed, Error: "boom",
	}); err != nil {
		t.Fatal(err)
	}
	nodes := []*layout.Node{node("0", "Inbox", 2)}
	rep, err := New(twoMessages(), j, Options{AccountDir: account, Workers: 1, PageSize: 2}).Audit(ctx, nodes)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Server != 2 || rep.Present != 1 || rep.Missing != 1 || rep.Failed != 1 || rep.Complete {
		t.Fatalf("report = %+v", rep)
	}
	folder := rep.Folders[0]
	if len(folder.MissingSample) != 1 || folder.MissingSample[0] != "m2" {
		t.Fatalf("missing sample = %v", folder.MissingSample)
	}

	// A file with the wrong size does not count as present.
	if err := os.WriteFile(dest, []byte("short"), 0o644); err != nil {
		t.Fatal(err)
	}
	rep, err = New(twoMessages(), j, Options{AccountDir: account, Workers: 1, PageSize: 2}).Audit(ctx, nodes)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Present != 0 || rep.Missing != 2 || rep.Complete {
		t.Fatalf("size mismatch report = %+v", rep)
	}
}

func TestAuditWithoutJournalReportsEverythingMissing(t *testing.T) {
	account := filepath.Join(t.TempDir(), "acct")
	rep, err := New(twoMessages(), nil, Options{AccountDir: account, Workers: 1, PageSize: 2}).Audit(
		context.Background(), []*layout.Node{node("0", "Inbox", 2)})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Server != 2 || rep.Present != 0 || rep.Missing != 2 || rep.Complete {
		t.Fatalf("report = %+v", rep)
	}
	if _, err := os.Stat(account); !os.IsNotExist(err) {
		t.Fatalf("audit wrote to the account dir (stat err = %v)", err)
	}
}

func TestAuditFolderErrors(t *testing.T) {
	nodes := []*layout.Node{node("0", "Inbox", 2)}

	f := newFake()
	f.listErr["0"] = errors.New("list boom")
	rep, err := New(f, nil, Options{Workers: 1, PageSize: 2}).Audit(context.Background(), nodes)
	if err != nil {
		t.Fatal(err)
	}
	if rep.FailedFolders != 1 || rep.Complete {
		t.Fatalf("report = %+v", rep)
	}
	if len(rep.Folders) != 1 || !strings.Contains(rep.Folders[0].Error, "list boom") {
		t.Fatalf("folders = %+v", rep.Folders)
	}

	fa := newFake()
	fa.listErr["0"] = mailapi.ErrAuth
	rep, err = New(fa, nil, Options{Workers: 1, PageSize: 2}).Audit(context.Background(), nodes)
	if !errors.Is(err, mailapi.ErrAuth) {
		t.Fatalf("err = %v, want ErrAuth", err)
	}
	if rep.Complete {
		t.Fatalf("auth failure reported complete: %+v", rep)
	}
}

func TestAuditSelectedFoldersOnly(t *testing.T) {
	f := newFake()
	f.pages["0"] = map[int][]mailapi.Thread{0: {{ID: "t1", Length: 1, Last: "m1", Folder: "0"}}}
	f.pages["2"] = map[int][]mailapi.Thread{0: {{ID: "t2", Length: 1, Last: "m2", Folder: "2"}}}
	nodes := []*layout.Node{node("0", "Inbox", 1), node("2", "Sent", 1)}
	rep, err := New(f, nil, Options{Workers: 1, PageSize: 2, Folders: []string{"2"}}).Audit(context.Background(), nodes)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Folders) != 1 || rep.Folders[0].Path != "Sent" || rep.Server != 1 {
		t.Fatalf("report = %+v", rep)
	}
}
