package extract

import (
	"testing"
)

func TestTicketExtractionAndDenylist(t *testing.T) {
	ex := New([]string{"ENG", "PROJ"})

	branchEnts := ex.FromBranch("ops-109-access-allowlist")
	if len(branchEnts) != 1 || branchEnts[0].Value != "OPS-109" {
		t.Fatalf("unexpected branch entities: %+v", branchEnts)
	}

	text := "Fixed ENG-1042 and PROJ-5825 (plus OPS-200) using UTF-8, SHA-256, GPT-6, ISO-8601, and https://acme.atlassian.net/browse/APP-537 plus https://github.com/acme-org/acme-app/pull/628"
	ents := ex.FromText(text, "user", 1, true)

	gotJira := map[string]bool{}
	gotPR := map[string]bool{}
	for _, e := range ents {
		switch e.Kind {
		case "jira":
			gotJira[e.Value] = true
		case "pr":
			gotPR[e.Value] = true
		}
	}
	for _, want := range []string{"ENG-1042", "PROJ-5825", "OPS-200", "APP-537"} {
		if !gotJira[want] {
			t.Fatalf("missing jira key %s in %+v", want, gotJira)
		}
	}
	for _, bad := range []string{"UTF-8", "SHA-256", "GPT-6", "ISO-8601"} {
		if gotJira[bad] {
			t.Fatalf("unexpected false-positive key %s", bad)
		}
	}
	if !gotPR["https://github.com/acme-org/acme-app/pull/628"] {
		t.Fatalf("missing PR URL in %+v", gotPR)
	}
}

func TestApplyPatchAndExecHeadline(t *testing.T) {
	patch := "*** Begin Patch\n*** Update File: app/Foo.kt\n*** Add File: app/Bar.kt\n*** Delete File: app/Old.kt\n*** End Patch"
	files := ApplyPatchFiles(patch, "/repo", 5)
	if len(files) != 3 {
		t.Fatalf("got %d files, want 3", len(files))
	}
	if files[0].Op != "edit" || files[0].AbsPath != "/repo/app/Foo.kt" {
		t.Fatalf("unexpected first file: %+v", files[0])
	}
	if files[1].Op != "write" || files[2].Op != "delete" {
		t.Fatalf("unexpected ops: %+v", files)
	}

	h := ExecCmdHeadline(`tools.exec_command({cmd: "go test ./...", workdir: "/repo"})`)
	if h != "go test ./..." {
		t.Fatalf("got headline %q", h)
	}
}
