package tools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MichaelKinsy/PiG/internal/codingagent/filetracking"
)

func TestFileWritesInCommand(t *testing.T) {
	cases := []struct {
		name    string
		cmd     string
		wantLen int
		wantHow string
		wantTgt string
	}{
		{
			name:    "sed_in_place",
			cmd:     `sed -i 's/foo/bar/g' src/app.go`,
			wantLen: 1,
			wantHow: "sed -i",
			wantTgt: "src/app.go",
		},
		{
			name:    "perl_in_place",
			cmd:     `perl -pi -e 's/a/b/g' main.go`,
			wantLen: 1,
			wantHow: "perl -i",
			wantTgt: "main.go",
		},
		{
			name:    "echo_redirect",
			cmd:     `echo "hello" > out.txt`,
			wantLen: 1,
			wantHow: "a redirection",
			wantTgt: "out.txt",
		},
		{
			name:    "cat_heredoc_redirect",
			cmd:     "cat <<'EOF' > config.json\n{\"a\":1}\nEOF\n",
			wantLen: 1,
			wantHow: "a redirection",
			wantTgt: "config.json",
		},
		{
			name:    "tee_heredoc",
			cmd:     "cat <<EOF | tee a.txt\nhi\nEOF\n",
			wantLen: 1,
			wantHow: "tee",
			wantTgt: "a.txt",
		},
		{
			name:    "append_ignored",
			cmd:     `echo "log" >> app.log`,
			wantLen: 0,
		},
		{
			name:    "scratch_tmp_ignored",
			cmd:     `echo "tmp" > /tmp/scratch.txt`,
			wantLen: 0,
		},
		{
			name:    "cd_tmp_ignored",
			cmd:     `cd /tmp && echo "x" > test.txt`,
			wantLen: 0,
		},
		{
			name:    "quoted_ssh_ignored",
			cmd:     `ssh host 'sed -i s/a/b/ file.txt'`,
			wantLen: 0,
		},
		{
			name:    "program_output_ignored",
			cmd:     `make > build.log`,
			wantLen: 0,
		},
		{
			name:    "sed_glob_ignored",
			cmd:     `sed -i 's/a/b/' *.txt`,
			wantLen: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := FileWritesInCommand(tc.cmd)
			if len(got) != tc.wantLen {
				t.Fatalf("FileWritesInCommand(%q) len = %d (%+v), want %d", tc.cmd, len(got), got, tc.wantLen)
			}
			if tc.wantLen == 1 {
				if got[0].How != tc.wantHow || got[0].Target != tc.wantTgt {
					t.Errorf("got %+v, want How=%q Target=%q", got[0], tc.wantHow, tc.wantTgt)
				}
			}
		})
	}
}

func TestFilesShownByCat(t *testing.T) {
	dir, files := FilesShownByCat("cd sub && cat -n a.go b.go")
	if dir != "sub" || len(files) != 2 || files[0] != "a.go" || files[1] != "b.go" {
		t.Fatalf("got (%q, %+v)", dir, files)
	}
	if _, f := FilesShownByCat("cat a.go | grep foo"); len(f) != 0 {
		t.Fatalf("piped cat should return empty, got %+v", f)
	}
	if _, f := FilesShownByCat("cat -A a.go"); len(f) != 0 {
		t.Fatalf("cat -A should return empty, got %+v", f)
	}
}

func TestFileWriteRefusalAndWatchFiles(t *testing.T) {
	writes := FileWritesInCommand("sed -i 's/a/b/' dir/file.go")
	refusal := FileWriteRefusal(writes)
	// µPi: microPi's fileWriteRefusal wording.
	want := "Not run: the command changes dir/file.go (sed -i). Change files with edit (exact replacement with background compiler checks) or write (whole files). Appending (`>>`), files under /tmp, and a program's output redirected into a file run."
	if refusal != want {
		t.Fatalf("refusal = %q, want %q", refusal, want)
	}

	dir := t.TempDir()
	p := filepath.Join(dir, "x.txt")
	if err := os.WriteFile(p, []byte("line1\nline2\nline3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Only files that exist are watched: a new file has no compiler errors to compare.
	snaps := WatchFiles(dir, FileWritesInCommand("sed -i 's/line2/LINE2/' x.txt; echo new > new.txt"))
	if len(snaps) != 1 {
		t.Fatalf("expected 1 snapshot, got %d", len(snaps))
	}
	if err := os.WriteFile(p, []byte("line1\nLINE2\nline3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	tr := filetracking.NewTracker()
	changes := CheckChangedFiles(snaps, tr)
	if len(changes) != 1 || changes[0].StartLine != 2 || changes[0].EndLine != 2 {
		t.Fatalf("unexpected changes: %+v", changes)
	}
	if got := FormatChangedFiles(changes); got != "\n\nx.txt changed at line 2." {
		t.Fatalf("report = %q", got)
	}
	if got := FormatChangedFiles([]WatchedFileChange{{Target: "a.go", StartLine: 3, EndLine: 5}}); got != "\n\na.go changed in lines 3-5." {
		t.Fatalf("report = %q", got)
	}
	if !tr.StateTracker().HasBeenRead(p) {
		t.Fatal("expected tracker to record modified file")
	}
}

// µPi: guards BSD/GNU sed -i variants, intact ${VAR} tokenization (including ${TMPDIR}), and heredoc/here-string parsing.
func TestFileWritesInCommandHardening(t *testing.T) {
	singleTargetCases := []struct {
		name    string
		cmd     string
		wantHow string
		wantTgt string
	}{
		{"bsd_sed_empty_single", `sed -i '' 's/a/b/' file.go`, "sed -i", "file.go"},
		{"bsd_sed_empty_double", `sed -i "" 's/a/b/' file.go`, "sed -i", "file.go"},
		{"bsd_sed_dot_bak", `sed -i .bak 's/a/b/' file.go`, "sed -i", "file.go"},
		{"bsd_sed_empty_then_e", `sed -i '' -e 's/a/b/' file.go`, "sed -i", "file.go"},
		{"bsd_sed_bak_then_e", `sed -i .bak -e 's/a/b/' file.go`, "sed -i", "file.go"},
		{"bsd_sed_e_then_empty", `sed -e 's/a/b/' -i '' file.go`, "sed -i", "file.go"},
		{"bsd_sed_e_then_bak", `sed -e 's/a/b/' -i .bak file.go`, "sed -i", "file.go"},
		{"gnu_sed_e_then_dotfile", `sed -e 's/a/b/' -i .env`, "sed -i", ".env"},
		{"gnu_sed_e_then_dotslash", `sed -e 's/a/b/' -i ./file.go`, "sed -i", "./file.go"},
		{"gnu_sed_attached_bak", `sed -i.bak 's/a/b/' file.go`, "sed -i", "file.go"},
		{"gnu_sed_attached_empty", `sed -i'' 's/a/b/' file.go`, "sed -i", "file.go"},
		{"bsd_sed_Ei_empty", `sed -Ei '' 's/a/b/' file.go`, "sed -i", "file.go"},
		{"bsd_sed_ni_empty", `sed -ni '' 's/a/b/p' file.go`, "sed -i", "file.go"},
		{"bsd_sed_Ei_bak", `sed -Ei .bak 's/a/b/' file.go`, "sed -i", "file.go"},
		{"bsd_sed_empty_f", `sed -i '' -f script.sed file.go`, "sed -i", "file.go"},
		{"bsd_sed_empty_attached_e", `sed -i '' -e's/a/b/' file.go`, "sed -i", "file.go"},
		{"gnu_sed_attached_e", `sed -i -e's/a/b/' file.go`, "sed -i", "file.go"},
		{"gnu_sed_attached_f", `sed -i -fscript.sed file.go`, "sed -i", "file.go"},
		{"gnu_sed_f", `sed -i -f script.sed file.go`, "sed -i", "file.go"},
		{"gnu_sed_long_in_place", `sed --in-place 's/a/b/' file.go`, "sed -i", "file.go"},
		{"gnu_sed_long_in_place_bak", `sed --in-place=.bak 's/a/b/' file.go`, "sed -i", "file.go"},
		{"gnu_sed_long_expr", `sed --expression='s/a/b/' -i file.go`, "sed -i", "file.go"},
		{"gnu_sed_line_length_sep", `sed -i --line-length 80 's/a/b/' file.go`, "sed -i", "file.go"},
		{"gnu_sed_line_length_eq", `sed -i --line-length=80 's/a/b/' file.go`, "sed -i", "file.go"},
		{"gnu_sed_line_length_abbr", `sed -i --l 80 's/a/b/' file.go`, "sed -i", "file.go"},
		{"gnu_sed_abbr_i", `sed --i 's/a/b/' file.go`, "sed -i", "file.go"},
		{"gnu_sed_abbr_in", `sed --in 's/a/b/' file.go`, "sed -i", "file.go"},
		{"gnu_sed_abbr_in_p_bak", `sed --in-p=.bak 's/a/b/' file.go`, "sed -i", "file.go"},
		{"gnu_sed_abbr_ex_eq", `sed --ex='s/a/b/' -i file.go`, "sed -i", "file.go"},
		{"gnu_sed_abbr_ex_multi", `sed -i --ex 's/a/b/' --ex 's/b/c/' file.go`, "sed -i", "file.go"},
		{"gnu_sed_abbr_fi_eq", `sed -i --fi=script.sed file.go`, "sed -i", "file.go"},
		{"gnu_sed_abbr_fi_sep", `sed -i --fi script.sed file.go`, "sed -i", "file.go"},
		{"gnu_sed_follow_symlinks", `sed -i --follow-symlinks 's/a/b/' file.go`, "sed -i", "file.go"},
		{"gnu_sed_abbr_fo", `sed -i --fo 's/a/b/' file.go`, "sed -i", "file.go"},
		{"bsd_sed_double_dash", `sed -i '' -- 's/a/b/' file.go`, "sed -i", "file.go"},
		{"perl_attached_bak", `perl -i.bak -pe 's/a/b/g' main.go`, "perl -i", "main.go"},
		{"perl_attached_e", `perl -pi -e's/a/b/' main.go`, "perl -i", "main.go"},
		{"perl_combined_pie", `perl -pie 's/a/b/' main.go`, "perl -i", "main.go"},
		{"perl_separate_i", `perl -i -pe 's/a/b/g' main.go`, "perl -i", "main.go"},
		{"perl_slurp_0777pi", `perl -0777pi -e 's/a/b/' main.go`, "perl -i", "main.go"},
		{"perl_slurp_00pi", `perl -00pi -e 's/a/b/' main.go`, "perl -i", "main.go"},
		{"perl_lpi", `perl -lpi -e 's/a/b/' main.go`, "perl -i", "main.go"},
		{"perl_l012pi", `perl -l012pi -e 's/a/b/' main.go`, "perl -i", "main.go"},
		{"perl_li_pe", `perl -li -pe 's/a/b/' main.go`, "perl -i", "main.go"},
		{"var_in_sed_expr", `VAL=NEW_VAL; sed -i '' s/old_val/${VAL}/ var_sed.txt`, "sed -i", "var_sed.txt"},
		{"var_in_env_assign_redir", `TAG=${EMPTY:-ok} echo VAR_REDIR_OK > var_redir.txt`, "a redirection", "var_redir.txt"},
		{"heredoc_dash_tab_delim", "cat <<-\tEOF > heredoc_tab.txt\n\tHEREDOC_TAB_OK\n\tEOF", "a redirection", "heredoc_tab.txt"},
		{"heredoc_backslash_delim", "cat <<\\EOF > heredoc_bs.txt\nHEREDOC_BS_OK\nEOF", "a redirection", "heredoc_bs.txt"},
		{"heredoc_dash_backslash_delim", "cat <<-\\EOF > heredoc_bs_tab.txt\n\tline\n\tEOF\n", "a redirection", "heredoc_bs_tab.txt"},
		{"brace_group_redir", `{ echo hi > out.txt; }`, "a redirection", "out.txt"},
	}
	for _, tc := range singleTargetCases {
		t.Run(tc.name, func(t *testing.T) {
			got := FileWritesInCommand(tc.cmd)
			if len(got) != 1 || got[0].How != tc.wantHow || got[0].Target != tc.wantTgt {
				t.Fatalf("FileWritesInCommand(%q) = %+v, want [{How:%q Target:%q}]", tc.cmd, got, tc.wantHow, tc.wantTgt)
			}
		})
	}

	zeroTargetCases := []struct {
		name string
		cmd  string
	}{
		{"bsd_sed_multi_file", `sed -i '' 's/a/b/' a.go b.go`},
		{"bsd_sed_glob", `sed -i '' 's/a/b/' *.txt`},
		{"bsd_sed_scratch", `sed -i '' 's/a/b/' /tmp/foo.txt`},
		{"sed_i_after_double_dash", `sed 's/a/b/' -- -i`},
		{"sed_readonly_attached_e_with_i", `sed -e's/i/j/' a.txt`},
		{"sed_readonly_line_length", `sed --line-length 80 's/a/b/' file.go`},
		{"sed_follow_symlinks_no_file", `sed -i --follow-symlinks 's/a/b/'`},
		{"perl_readonly_Mstrict", `perl -Mstrict -e 'print' a.txt`},
		{"perl_readonly_Mwarnings", `perl -Mwarnings -e 'print' a.txt`},
		{"perl_readonly_MFileFind", `perl -MFile::Find -e 'print' a.txt`},
		{"perl_readonly_I_inc", `perl -Ilib/inc -e 'print' a.txt`},
		{"perl_readonly_Cio", `perl -Cio -e 'print' a.txt`},
		{"perl_readonly_dDProf", `perl -d:DProf -e 'print' a.txt`},
		{"perl_readonly_Vinstallbin", `perl -V:installbin`},
		{"perl_readonly_0777", `perl -0777 -e 'print' a.txt`},
		{"perl_readonly_0x0a", `perl -0x0a -e 'print' a.txt`},
		{"tmpdir_braced_scratch", `echo hi > ${TMPDIR}/scratch.txt`},
	}
	for _, tc := range zeroTargetCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := FileWritesInCommand(tc.cmd); len(got) != 0 {
				t.Fatalf("FileWritesInCommand(%q) = %+v, want none", tc.cmd, got)
			}
		})
	}
}

// µPi: guards heredoc exact vs <<- tab-stripping, CRLF, multiple heredocs, unterminated heredoc panic safety,
// here-string <<<, and nested/quoted ${...} tokenization in ParseShellSegments.
func TestParseShellSegmentsHeredocAndBraces(t *testing.T) {
	// Exact <<EOF ignores indented "  EOF" and "\tEOF" inside body.
	cmdExact := "cat <<EOF > a.txt\n  EOF\necho fake > fake.txt\n\tEOF\necho fake2 > fake2.txt\nEOF\necho real > real.txt"
	got := FileWritesInCommand(cmdExact)
	if len(got) != 2 || got[0].Target != "a.txt" || got[1].Target != "real.txt" {
		t.Fatalf("exact heredoc writes = %+v, want [a.txt real.txt]", got)
	}

	// <<-EOF strips leading tabs ONLY (not spaces, not trailing spaces).
	cmdStripTabs := "cat <<-EOF > a.txt\n  EOF\necho fake > fake.txt\n\tEOF \necho fake2 > fake2.txt\n\t\tEOF\necho real > real.txt"
	got = FileWritesInCommand(cmdStripTabs)
	if len(got) != 2 || got[0].Target != "a.txt" || got[1].Target != "real.txt" {
		t.Fatalf("<<- heredoc writes = %+v, want [a.txt real.txt]", got)
	}

	// CRLF heredoc does not attach \r to filenames.
	cmdCRLF := "cat <<-EOF > crlf.txt\r\n\tbody\r\n\tEOF\r\necho ok > next.txt\r\n"
	got = FileWritesInCommand(cmdCRLF)
	if len(got) != 2 || got[0].Target != "crlf.txt" || got[1].Target != "next.txt" {
		t.Fatalf("CRLF heredoc writes = %+v, want [crlf.txt next.txt]", got)
	}

	// Multiple heredocs on one line.
	cmdMulti := "cat <<EOF1 <<EOF2 > out.txt\nbody1\nEOF1\nbody2\nEOF2\necho ok > after.txt"
	got = FileWritesInCommand(cmdMulti)
	if len(got) != 2 || got[0].Target != "out.txt" || got[1].Target != "after.txt" {
		t.Fatalf("multi heredoc writes = %+v, want [out.txt after.txt]", got)
	}

	// Unterminated first heredoc with a second queued must NOT panic.
	cmdUnterm := "cat <<A <<B > out.txt\nunterminated"
	got = FileWritesInCommand(cmdUnterm)
	if len(got) != 1 || got[0].Target != "out.txt" {
		t.Fatalf("unterminated multi heredoc writes = %+v, want [out.txt]", got)
	}

	// Here-string <<< must consume its word (not misparse as heredoc or leak into cat's file args),
	// so `cat <<< "hi" > a.txt` is detected as an authored write alongside `echo ok > b.txt`.
	cmdHereStr := "cat <<< \"hi\" > a.txt\necho ok > b.txt"
	got = FileWritesInCommand(cmdHereStr)
	if len(got) != 2 || got[0].Target != "a.txt" || got[1].Target != "b.txt" {
		t.Fatalf("here-string writes = %+v, want [a.txt b.txt]", got)
	}
	// Plain input redirection `<` copies an existing file rather than authoring literal text.
	if got := FileWritesInCommand("cat < src.txt > dst.txt"); len(got) != 0 {
		t.Fatalf("cat < src.txt > dst.txt writes = %+v, want none", got)
	}

	// Nested, quoted, escaped, and unclosed ${...} words stay intact without panicking.
	segs := ParseShellSegments(`echo ${FOO:-${BAR}} ${X:-"a}b"} ${Y:-'c}d'} ${Z:-\}}`)
	if len(segs) != 1 || len(segs[0]) != 1 || len(segs[0][0].Words) != 5 {
		t.Fatalf("nested ${...} words = %+v, want 5 words", segs)
	}
	unclosed := ParseShellSegments(`echo ${UNCLOSED`)
	if len(unclosed) != 1 || len(unclosed[0]) != 1 || len(unclosed[0][0].Words) != 2 {
		t.Fatalf("unclosed ${...} words = %+v, want 2 words", unclosed)
	}

	// Bare '{' inside ${...} must NOT increase brace depth and swallow subsequent redirects/commands.
	cmdBareBrace := "echo ${A:-{} > out.txt\necho ok > second.txt"
	got = FileWritesInCommand(cmdBareBrace)
	if len(got) != 2 || got[0].Target != "out.txt" || got[1].Target != "second.txt" {
		t.Fatalf("bare '{' inside ${...} writes = %+v, want [out.txt second.txt]", got)
	}

	// POSIX empty heredoc delimiters <<'', <<"", and <<-'' terminate on an empty line.
	for _, emptyHD := range []struct {
		name string
		cmd  string
	}{
		{"single_empty", "cat <<'' > a.txt\nbody\necho fake > fake.txt\n\necho real > real.txt"},
		{"double_empty", "cat <<\"\" > a.txt\nbody\necho fake > fake.txt\n\necho real > real.txt"},
		{"strip_tabs_empty", "cat <<-'' > a.txt\nbody\necho fake > fake.txt\n\t\t\necho real > real.txt"},
	} {
		t.Run(emptyHD.name, func(t *testing.T) {
			w := FileWritesInCommand(emptyHD.cmd)
			if len(w) != 2 || w[0].Target != "a.txt" || w[1].Target != "real.txt" {
				t.Fatalf("empty heredoc (%s) writes = %+v, want [a.txt real.txt]", emptyHD.name, w)
			}
		})
	}
}

// µPi: guards all 31 Perl 5.38 switches (attached-only -F/-M/-m/-C/-D/-x, next-argv -e/-E/-I,
// conditional attached -d[t][:MOD|=MOD] and -V[:var], -0x<hex>, and positional-stop semantics).
func TestParsePerlArgsExhaustive(t *testing.T) {
	mustDetect := []struct {
		name string
		cmd  string
	}{
		{"F_standalone", `perl -F -pi -e 's/old/new/' main.go`},
		{"aF_clustered", `perl -aF -pi -e 's/old/new/' main.go`},
		{"pF_clustered", `perl -pF -i -e 's/old/new/' main.go`},
		{"aF_attached", `perl -aF: -pi -e 's/old/new/' main.go`},
		{"F_regex_attached", `perl -F/:/ -pi -e 's/old/new/' main.go`},
		{"C_standalone", `perl -C -pi -e 's/old/new/' main.go`},
		{"CS_attached", `perl -CS -pi -e 's/old/new/' main.go`},
		{"D_standalone", `perl -D -pi -e 's/old/new/' main.go`},
		{"D0_attached", `perl -D0 -pi -e 's/old/new/' main.go`},
		{"d_standalone", `perl -d -pi -e 's/old/new/' main.go`},
		{"dpi_clustered", `perl -dpi -e 's/old/new/' main.go`},
		{"di_clustered", `perl -di -p -e 's/old/new/' main.go`},
		{"dtpi_clustered", `perl -dtpi -e 's/old/new/' main.go`},
		{"dti_clustered", `perl -dti -p -e 's/old/new/' main.go`},
		{"dt_then_pi", `perl -dt -pi -e 's/old/new/' main.go`},
		{"V_standalone", `perl -V -pi -e 's/old/new/' main.go`},
		{"Vpi_clustered", `perl -Vpi -e 's/old/new/' main.go`},
		{"Vi_clustered", `perl -Vi -pe 's/old/new/' main.go`},
		{"V_var_then_pi", `perl -V:osname -pi -e 's/old/new/' main.go`},
		{"I_separate", `perl -I /tmp -pi -e 's/old/new/' main.go`},
		{"pI_separate", `perl -pI /tmp -i -e 's/old/new/' main.go`},
		{"I_attached", `perl -I/tmp -pi -e 's/old/new/' main.go`},
		{"Mstrict_attached", `perl -Mstrict -pi -e 's/old/new/' main.go`},
		{"mstrict_attached", `perl -mstrict -pi -e 's/old/new/' main.go`},
		{"0x0a_then_pi", `perl -0x0a -pi -e 's/old/new/' main.go`},
		{"p0x0a_then_i", `perl -p0x0a -i -e 's/old/new/' main.go`},
		{"07770pi", `perl -07770pi -e 's/old/new/' main.go`},
		{"l0123pi", `perl -l0123pi -e 's/old/new/' main.go`},
		{"gpi", `perl -gpi -e 's/old/new/' main.go`},
		{"e_before_pi", `perl -e 's/old/new/' -pi main.go`},
		{"E_before_pi", `perl -E 's/old/new/' -pi main.go`},
		{"pi_attached_E", `perl -pi -E's/old/new/' main.go`},
		{"pE_attached_then_i", `perl -pE's/old/new/' -i main.go`},
		{"noarg_cluster", `perl -awWXfU -pi -e 's/old/new/' main.go`},
	}
	for _, tc := range mustDetect {
		t.Run("detect_"+tc.name, func(t *testing.T) {
			got := FileWritesInCommand(tc.cmd)
			if len(got) != 1 || got[0].How != "perl -i" || got[0].Target != "main.go" {
				t.Fatalf("FileWritesInCommand(%q) = %+v, want [{How:\"perl -i\" Target:\"main.go\"}]", tc.cmd, got)
			}
		})
	}

	mustIgnore := []struct {
		name string
		cmd  string
	}{
		{"F_hi_attached", `perl -F/hi/ -e 'print' main.go`},
		{"Fi_attached", `perl -Fi -e 'print' main.go`},
		{"Fpi_attached", `perl -Fpi -e 's/old/new/' main.go`},
		{"Mpi_attached", `perl -Mpi -e 'print' main.go`},
		{"mpi_attached", `perl -mpi -e 'print' main.go`},
		{"I_consumes_pi", `perl -I -pi -e 's/old/new/' main.go`},
		{"I_attached_dash_i", `perl -I-i -e 'print' main.go`},
		{"pI_consumes_i", `perl -pI -i -e 's/old/new/' main.go`},
		{"Ci_attached", `perl -Ci -e 'print' main.go`},
		{"Di_attached", `perl -Di -e 'print' main.go`},
		{"xi_attached", `perl -xi -e 'print' main.go`},
		{"d_colon_pi", `perl -d:pi -e 's/old/new/' main.go`},
		{"dt_colon_pi", `perl -dt:pi -e 's/old/new/' main.go`},
		{"d_eq_pi", `perl -d=pi -e 's/old/new/' main.go`},
		{"dt_eq_pi", `perl -dt=pi -e 's/old/new/' main.go`},
		{"V_colon_pi", `perl -V:pi -e 's/old/new/' main.go`},
		{"0x69_hex", `perl -0x69 -e 'print' main.go`},
		{"stop_at_script", `perl script.pl -i main.go`},
		{"stop_at_script_with_s", `perl -s script.pl -i main.go`},
		{"stop_after_file", `perl -e 'print' main.go -i`},
		{"stop_at_dash", `perl - -pi -e 's/old/new/' main.go`},
		{"multi_file_with_trailing_flag", `perl -pi -e 's/old/new/' main.go -x`},
		{"trailing_I", `perl -I`},
		{"trailing_e", `perl -e`},
		{"trailing_E", `perl -E`},
		{"trailing_d", `perl -d`},
		{"trailing_V", `perl -V`},
		{"trailing_F", `perl -F`},
	}
	for _, tc := range mustIgnore {
		t.Run("ignore_"+tc.name, func(t *testing.T) {
			if got := FileWritesInCommand(tc.cmd); len(got) != 0 {
				t.Fatalf("FileWritesInCommand(%q) = %+v, want none", tc.cmd, got)
			}
		})
	}
}

// µPi: guards iterative O(N) ParseShellSegments handling of double-quoted "${...}", $(...),
// two-phase $'...', $"...", case...esac, bit-shift arithmetic, line continuations, |&, &, and stress inputs.
func TestParseShellSegmentsBalancedSpansAndStress(t *testing.T) {
	singleTarget := []struct {
		name    string
		cmd     string
		wantHow string
		wantTgt string
	}{
		{"dq_param_inner_sq", `X="${UNSET:-"'"}"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"dq_param_inner_dq", `echo "${X:-"a"}" > out.txt`, "a redirection", "out.txt"},
		{"dq_param_nested_sq", `echo "${X:-${Y:-"'"}}" > out.txt`, "a redirection", "out.txt"},
		{"dq_param_escaped_dq", `echo "${X:-"a\"b"}" > out.txt`, "a redirection", "out.txt"},
		{"dq_param_dq_rbrace", `echo "${X:-"}"}" > out.txt`, "a redirection", "out.txt"},
		{"dq_param_sq_rbrace", `echo "${X:-'}'}" > out.txt`, "a redirection", "out.txt"},
		{"dq_param_sq_dq", `echo "${X:-'"'}" > out.txt`, "a redirection", "out.txt"},
		{"dq_param_sq_with_dq", `echo "${X:-'a"b'}" > out.txt`, "a redirection", "out.txt"},
		{"dq_param_ansic_rbrace", `echo "${X:-$'}'}" > out.txt`, "a redirection", "out.txt"},
		{"dq_param_bare_lbrace", `echo "${X:-{}" > out.txt`, "a redirection", "out.txt"},
		{"dq_escaped_dollar_brace", `echo "\${X:-"a"}" > out.txt`, "a redirection", "out.txt"},
		{"unquoted_param_nested_dq", `echo ${X:-"${Y:-"}"}"} > out.txt`, "a redirection", "out.txt"},
		{"unquoted_param_ansic", `echo ${X:-$'\'}'} > out.txt`, "a redirection", "out.txt"},
		{"ansic_escaped_sq", `echo $'\'' > out.txt`, "a redirection", "out.txt"},
		{"ansic_ctrl_boundary", `echo $'\c' > out.txt`, "a redirection", "out.txt"},
		{"ansic_ctrl_escaped_sq", `echo $'\c\'x' > out.txt`, "a redirection", "out.txt"},
		{"bsd_sed_ansic_empty", `sed -i $'' 's/a/b/' file.go`, "sed -i", "file.go"},
		{"bsd_sed_locale_empty", `sed -i $"" 's/a/b/' file.go`, "sed -i", "file.go"},
		{"bsd_sed_ansic_bak", `sed -i $'.bak' 's/a/b/' file.go`, "sed -i", "file.go"},
		{"sed_ansic_hex_flag", `sed $'-\x69' 's/a/b/' file.go`, "sed -i", "file.go"},
		{"sed_ansic_nul_trunc", `sed $'-i\x00junk' 's/a/b/' file.go`, "sed -i", "file.go"},
		{"dq_cmdsubst_sq_dq", `X="$(echo '"')"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"dq_cmdsubst_sq_ab", `echo "$(echo 'a"b')" > out.txt`, "a redirection", "out.txt"},
		{"dq_param_cmdsubst_sq_dq", `echo "${X:-$(echo '"')}" > out.txt`, "a redirection", "out.txt"},
		{"cmdsubst_hash_after_cmdsubst", `echo "$(echo $(true)#)" > out.txt`, "a redirection", "out.txt"},
		{"cmdsubst_hash_after_dq", `echo "$(echo "$(true)"#)" > out.txt`, "a redirection", "out.txt"},
		{"cmdsubst_hash_after_param", `echo "$(echo ${X:-$(true)}#)" > out.txt`, "a redirection", "out.txt"},
		{"cmdsubst_hash_after_array", "echo \"$(a=(1 2)#comment\necho '\"')\" > out.txt", "a redirection", "out.txt"},
		{"cmdsubst_case_as_arg", `echo "$(echo case)" > out.txt`, "a redirection", "out.txt"},
		{"cmdsubst_case_malformed_empty", `echo "$(case)" > out.txt`, "a redirection", "out.txt"},
		{"cmdsubst_case_malformed_word", `echo "$(case x)" > out.txt`, "a redirection", "out.txt"},
		{"cmdsubst_case_arm", `X="$(case a in a) echo '"' ;; esac)"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"cmdsubst_case_posix_lparen", `X="$(case a in (a|b) echo '"' ;; esac)"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"cmdsubst_heredoc_rparen", "X=\"$(cat <<EOF\n)\nEOF\n)\"; sed -i 's/a/b/' main.go", "sed -i", "main.go"},
		{"arith_bitshift_dq", "echo \"$((1 << 2))\n\"; echo ok > out.txt", "a redirection", "out.txt"},
		{"arith_bitshift_unquoted", "echo $((1 << 2))\necho ok > out.txt", "a redirection", "out.txt"},
		{"arith_bitshift_multiline", "echo $((1 << 2\n)) > out.txt", "a redirection", "out.txt"},
		{"arith_cmd_bitshift", "(( 1 << 2 ))\necho ok > out.txt", "a redirection", "out.txt"},
		{"arith_bitshift_in_cmdsubst", "echo \"$(echo $((1 << 2))\necho '\"')\" > out.txt", "a redirection", "out.txt"},
		{"dq_backtick_sq_dq", "echo \"`echo '\"'`\" > out.txt", "a redirection", "out.txt"},
		{"dq_backtick_escaped_dq", "echo \"`echo '\\\"'`\" > out.txt", "a redirection", "out.txt"},
		{"top_cmdsubst_semicolon", `echo $(true; false) > out.txt`, "a redirection", "out.txt"},
		{"top_cmdsubst_in_sed_expr", `sed -i s/a/$(echo b)/ file.go`, "sed -i", "file.go"},
		{"line_continuation_sed", "sed -i \\\n 's/a/b/' file.go", "sed -i", "file.go"},
		{"pipe_stderr_tee", `echo hi |& tee out.txt`, "tee", "out.txt"},
	}
	for _, tc := range singleTarget {
		t.Run(tc.name, func(t *testing.T) {
			got := FileWritesInCommand(tc.cmd)
			if len(got) != 1 || got[0].How != tc.wantHow || got[0].Target != tc.wantTgt {
				t.Fatalf("FileWritesInCommand(%q) = %+v, want [{How:%q Target:%q}]", tc.cmd, got, tc.wantHow, tc.wantTgt)
			}
		})
	}

	multiTarget := []struct {
		name    string
		cmd     string
		wantTgt []string
	}{
		{"heredoc_ansic_delim", "cat <<$'EOF' > a.txt\nbody\nEOF\necho ok > b.txt", []string{"a.txt", "b.txt"}},
		{"heredoc_ansic_hex_delim", "cat <<$'E\\x4fF' > a.txt\nbody\nEOF\necho ok > b.txt", []string{"a.txt", "b.txt"}},
		{"heredoc_locale_delim", "cat <<$\"EOF\" > a.txt\nbody\nEOF\necho ok > b.txt", []string{"a.txt", "b.txt"}},
		{"bg_amp_separator", `echo hi > a.txt & sed -i 's/a/b/' b.go`, []string{"a.txt", "b.go"}},
		{"nested_subshell_fallback", `((echo a > a.txt); (echo b > b.txt))`, []string{"a.txt", "b.txt"}},
	}
	for _, tc := range multiTarget {
		t.Run(tc.name, func(t *testing.T) {
			got := FileWritesInCommand(tc.cmd)
			if len(got) != len(tc.wantTgt) {
				t.Fatalf("FileWritesInCommand(%q) = %+v, want %d writes %v", tc.cmd, got, len(tc.wantTgt), tc.wantTgt)
			}
			for i, want := range tc.wantTgt {
				if got[i].Target != want {
					t.Errorf("write[%d].Target = %q, want %q", i, got[i].Target, want)
				}
			}
		})
	}

	// FilesShownByCat regression: parameter expansion must still return empty.
	if _, f := FilesShownByCat(`cat "${HOME}/a.go"`); len(f) != 0 {
		t.Fatalf("FilesShownByCat with ${HOME} = %+v, want empty", f)
	}

	// Malformed, unclosed, and deeply nested O(N) stress inputs must never panic or hang.
	malformedAndDeep := []string{
		`echo "${UNCLOSED`,
		`echo "${A:-"unclosed`,
		`echo "$(unclosed`,
		`echo $'\`,
		`echo $'\c`,
		`echo $'unclosed`,
		"echo \"`unclosed",
		`echo "$(case a in a) unclosed`,
		`echo "$[unclosed`,
		strings.Repeat(`"${`, 2500),
		strings.Repeat(`"$(`, 2500),
		strings.Repeat(`${`, 5000),
		strings.Repeat(`$(`, 5000),
	}
	for _, cmd := range malformedAndDeep {
		_ = ParseShellSegments(cmd)
		_ = FileWritesInCommand(cmd)
	}
}

// µPi: guards Iteration 5 hardening — strictly O(N) zero-backtracking (( stack, redirect/named-FD/
// process-subst/array-# parity, single-pass double-quote unescaping, quote-aware FilesShownByCat,
// [[ ... ]] / compound-command / prefix / for-header / arith-split / \<LF> continuations,
// CommandName wrappers, and RFC 2279 ANSI-C UTF-8 decoding.
func TestParseShellSegmentsIter5HardeningAndLinearStress(t *testing.T) {
	// 1. Strict O(N) wall-time assertions (guards against Theta(N^2) backtracking on `((').
	t.Run("linear_time_unclosed_parens_8000", func(t *testing.T) {
		cmd := strings.Repeat("(", 8000) + "true"
		start := time.Now()
		_ = FileWritesInCommand(cmd)
		if d := time.Since(start); d > 2*time.Second {
			t.Fatalf("8000 unclosed '(' took %v, want < 2s (O(N))", d)
		}
	})
	t.Run("linear_time_balanced_nested_subshells_8000", func(t *testing.T) {
		cmd := strings.Repeat("(", 8000) + "true" + strings.Repeat("); true", 7999) + "); sed -i 's/a/b/' main.go"
		start := time.Now()
		got := FileWritesInCommand(cmd)
		if d := time.Since(start); d > 2*time.Second {
			t.Fatalf("8000 balanced nested subshells took %v, want < 2s (O(N))", d)
		}
		if len(got) != 1 || got[0].How != "sed -i" || got[0].Target != "main.go" {
			t.Fatalf("got %+v, want [{How:sed -i Target:main.go}]", got)
		}
	})
	t.Run("linear_time_piped_nested_subshells_2000", func(t *testing.T) {
		cmd := strings.Repeat("echo 1 | ((", 2000) + "true" + strings.Repeat("); true)", 2000) + "; sed -i 's/a/b/' main.go"
		start := time.Now()
		got := FileWritesInCommand(cmd)
		if d := time.Since(start); d > 2*time.Second {
			t.Fatalf("2000 piped nested subshells took %v, want < 2s (O(N))", d)
		}
		if len(got) != 1 || got[0].How != "sed -i" || got[0].Target != "main.go" {
			t.Fatalf("got %+v, want [{How:sed -i Target:main.go}]", got)
		}
	})
	t.Run("linear_time_cmdsubst_nested_subshells_3000", func(t *testing.T) {
		cmd := `echo "$(` + strings.Repeat("(", 3000) + "true" + strings.Repeat("); true", 3000) + `)"; sed -i 's/a/b/' main.go`
		start := time.Now()
		got := FileWritesInCommand(cmd)
		if d := time.Since(start); d > 2*time.Second {
			t.Fatalf("3000 nested subshells in $(...) took %v, want < 2s (O(N))", d)
		}
		if len(got) != 1 || got[0].How != "sed -i" || got[0].Target != "main.go" {
			t.Fatalf("got %+v, want [{How:sed -i Target:main.go}]", got)
		}
	})

	// 2. Single-target detection cases across ((, redirects, named FDs, wrappers, double quotes,
	// [[ ... ]], compound+esac, prefixes, arith split, and \<LF> continuations.
	singleCases := []struct {
		name    string
		cmd     string
		wantHow string
		wantTgt string
	}{
		// (( arithmetic vs nested subshell & for((...))
		{"arith_bitshift_top", "(( 1 << 2 ))\nsed -i 's/a/b/' main.go", "sed -i", "main.go"},
		{"arith_inside_subshell_semi", `( (( 1 << 2 )); sed -i 's/a/b/' main.go )`, "sed -i", "main.go"},
		{"arith_inside_subshell_nl", "( (( 1 << 2 ))\nsed -i 's/a/b/' main.go )", "sed -i", "main.go"},
		{"subshell_space_before_rparen", `(( echo a > a.go ) )`, "a redirection", "a.go"},
		{"for_arith_bitshift", "for ((i=1<<2; i<10; i++)); do true; done\nsed -i 's/a/b/' main.go", "sed -i", "main.go"},
		{"for_nospace_arith_bitshift", "for((i=0; i << 1 < 2; i++)); do true; done\nsed -i 's/a/b/' main.go", "sed -i", "main.go"},
		{"for_nospace_after_then", "if true; then for((i=0; i << 1 < 2; i++)); do true; done; fi\nsed -i 's/a/b/' main.go", "sed -i", "main.go"},
		{"for_nospace_inside_cmdsubst", "echo \"$(for((i=0; i << 1 < 2; i++)); do\necho '\"'\ndone)\"; sed -i 's/a/b/' main.go", "sed -i", "main.go"},
		{"pipe_into_arith_cmd", `echo a > a.go | (( 1 << 2; 3 << 4 ))`, "a redirection", "a.go"},
		{"inline_array_inside_subshell", `( a=(1 2); (( 1 << 2 )); sed -i 's/a/b/' main.go )`, "sed -i", "main.go"},
		{"heredoc_rparen_inside_subshell", "(\ncat <<EOF\n)\nEOF\n); sed -i 's/a/b/' main.go", "sed -i", "main.go"},
		{"arith_lt_paren_not_procsubst", "(( 1 <(2) ))\nsed -i 's/a/b/' main.go", "sed -i", "main.go"},

		// Redirects, quoted-digit prefixes, named FDs, process substs, array #, VAR+=, wrappers
		{"redir_gtamp_file", `echo HIT >&main.go`, "a redirection", "main.go"},
		{"redir_gtamp_space_file", `echo HIT >& main.go`, "a redirection", "main.go"},
		{"redir_1gtamp_file", `echo HIT 1>&main.go`, "a redirection", "main.go"},
		{"redir_1gtamp_quoted_file", `echo HIT 1>&"main.go"`, "a redirection", "main.go"},
		{"redir_gtamp_1a", `echo HIT >&1a`, "a redirection", "1a"},
		{"redir_gtamp_quoted_linecont", "echo HIT >&\"ma\\\nin.go\"", "a redirection", "main.go"},
		{"redir_2gtamp1_then_out", `echo HIT 2>&1 >out.txt`, "a redirection", "out.txt"},
		{"redir_gtamp1_nospace_out", `echo HIT >&1>out.txt`, "a redirection", "out.txt"},
		{"redir_ampgt_out", `echo HIT &>out.txt`, "a redirection", "out.txt"},
		{"redir_1ltgt_out", `echo HIT 1<>out.txt`, "a redirection", "out.txt"},
		{"quoted_digit_dq_gt", `sed -i 's/a/b/' "123">/dev/null`, "sed -i", "123"},
		{"quoted_digit_sq_gt", `sed -i 's/a/b/' '123'>/dev/null`, "sed -i", "123"},
		{"quoted_digit_bs_gt", `sed -i 's/a/b/' \123>/dev/null`, "sed -i", "123"},
		{"quoted_digit_partial_gt", `sed -i 's/a/b/' 1"23">/dev/null`, "sed -i", "123"},
		{"quoted_digit_dq_lt", `sed -i 's/a/b/' "123"</dev/null`, "sed -i", "123"},
		{"quoted_digit_dq_herestr", `sed -i 's/a/b/' "123"<<<x`, "sed -i", "123"},
		{"sed_input_redir_space", `sed -i 's/a/b/' main.go < /dev/null`, "sed -i", "main.go"},
		{"sed_input_redir_nospace", `sed -i 's/a/b/' main.go</dev/null`, "sed -i", "main.go"},
		{"sed_herestr_redir", `sed -i 's/a/b/' main.go <<< 'ignored'`, "sed -i", "main.go"},
		{"sed_ltgt_redir", `sed -i 's/a/b/' main.go <> /dev/null`, "sed -i", "main.go"},
		{"sed_ltamp_redir", `sed -i 's/a/b/' main.go <&0`, "sed -i", "main.go"},
		{"perl_input_redir", `perl -pi -e 's/a/b/' main.go </dev/null`, "perl -i", "main.go"},
		{"sed_procsubst_script", `sed -i -f <(echo 's/a/b/') main.go`, "sed -i", "main.go"},
		{"tee_herestr", `tee a.txt <<< "hi"`, "tee", "a.txt"},
		{"named_fd_mid", `sed -i {fd}>/dev/null 's/a/b/' main.go`, "sed -i", "main.go"},
		{"named_fd_end", `sed -i 's/a/b/' main.go {fd}>/dev/null`, "sed -i", "main.go"},
		{"named_fd_arr", `sed -i 's/a/b/' main.go {fd[0]}>/dev/null`, "sed -i", "main.go"},
		{"named_fd_ltgt", `sed -i 's/a/b/' main.go {fd}<>/dev/null`, "sed -i", "main.go"},
		{"procsubst_in_cmdsubst_hash", `echo "$(cat <(true)#)"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"out_procsubst_in_cmdsubst_hash", `echo "$(cat >(true)#)"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"top_procsubst_hash", `cat <(true)#; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"top_out_procsubst_hash", `cat >(true)#; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"top_redir_procsubst_hash", `echo hi > >(cat)#; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"top_array_hash", `a=(1 2)#; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"top_empty_array_hash", `a=()#; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"top_func_nospace_brace", `f(){ sed -i 's/a/b/' main.go; }`, "sed -i", "main.go"},
		{"top_echo_brace_expansion", `echo {a,b} > out.txt`, "a redirection", "out.txt"},
		{"env_append_sed", `VAR+=foo sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"env_append_echo", `VAR+=foo echo HIT > main.go`, "a redirection", "main.go"},
		{"wrapper_time_p", `time -p sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"wrapper_exec", `exec sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"wrapper_exec_a", `exec -a myname sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"wrapper_nohup", `nohup sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"wrapper_builtin", `builtin echo hi > main.go`, "a redirection", "main.go"},
		{"wrapper_command_p", `command -p sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"wrapper_command_dd", `command -- sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"wrapper_env_i", `env -i sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"wrapper_env_u", `env -u FOO sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"wrapper_nice_n", `nice -n 5 sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"wrapper_sudo_u", `sudo -u root sed -i 's/a/b/' main.go`, "sed -i", "main.go"},

		// Double-quote unescaping
		{"dq_linecont_sed", "\"s\\\ned\" -i 's/a/b/' main.go", "sed -i", "main.go"},
		{"dq_linecont_perl", "\"p\\\nerl\" -pi -e 's/a/b/' main.go", "perl -i", "main.go"},
		{"dq_linecont_echo", "\"e\\\ncho\" HIT > main.go", "a redirection", "main.go"},
		{"dq_linecont_target", "sed -i 's/a/b/' \"ma\\\nin.go\"", "sed -i", "main.go"},
		{"dq_escaped_dollar_target", `sed -i 's/a/b/' "main\$x.go"`, "sed -i", "main$x.go"},
		{"dq_linecont_empty_bsd_backup", "sed -i \"\\\n\" 's/a/b/' main.go", "sed -i", "main.go"},
		{"locale_dq_linecont_sed", "$\"s\\\ned\" -i 's/a/b/' main.go", "sed -i", "main.go"},
		{"dq_param_backtick_nested", "echo \"${UNSET:-\\\"`echo \\\\\\\"a\\\\\\\"`\\\"}\"; sed -i 's/a/b/' main.go", "sed -i", "main.go"},

		// scanBalancedShellSpan: esac#1, in(pat), compound+esac, [[ ... ]], S2, S7, S8
		{"case_esac_hash1", `X="$(case a in a) echo hi; esac#1 ;; b) echo '"' ;; esac)"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"case_in_nospace_nested", `X="$(case a in(a) case b in c) echo 1 ;; esac ;; d) echo '"' ;; esac)"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"case_in_nospace_nl_esac", "echo \"$(case x in(a) echo hi\nesac)\"; sed -i 's/a/b/' main.go", "sed -i", "main.go"},
		{"case_compound_subshell_esac", `echo "$(case x in a) (true) esac)"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"case_compound_subshell_nospace_esac", `echo "$(case x in a) (true)esac)"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"case_compound_arith_esac", `echo "$(case x in a) ((1)) esac)"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"case_compound_arith_nospace_esac", `echo "$(case x in a) ((1))esac)"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"case_compound_brace_esac", `echo "$(case x in a) { true; } esac)"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"case_compound_nested_brace_esac", `echo "$(case x in a) { (true) } esac)"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"case_compound_case_esac", `echo "$(case x in a) case y in b) true;; esac esac)"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"case_compound_if_esac", `echo "$(case x in a) if true; then true; fi esac)"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"case_compound_if_subshell_fi_esac", `echo "$(case x in a) if true; then (true) fi esac)"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"case_compound_for_esac", `echo "$(case x in a) for i in 1; do true; done esac)"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"case_compound_for_arith_esac", `echo "$(case x in a) for ((i=0;i<1;i++)); do true; done esac)"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"case_compound_while_esac", `echo "$(case x in a) while false; do true; done esac)"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"case_compound_until_esac", `echo "$(case x in a) until true; do true; done esac)"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"case_compound_select_esac", `echo "$(case x in a) select i in 1; do break; done esac)"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"case_compound_dbracket_esac", `echo "$(case x in a) [[ 1 == 1 ]] esac)"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"case_compound_dbracket_parens_esac", `echo "$(case x in a) [[ ( 1 == 1 ) ]] esac)"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"case_compound_dbracket_case_eq_esac", `echo "$(case x in a) [[ case == esac ]] esac)"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"case_neg_echo_rbrace_esac", `X="$(case a in a) echo } esac ;; b) echo '"' ;; esac)"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"case_neg_echo_fi_esac", `X="$(case a in a) echo fi esac ;; b) echo '"' ;; esac)"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"case_neg_echo_done_esac", `X="$(case a in a) echo done esac ;; b) echo '"' ;; esac)"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"case_neg_echo_dbracket_esac", `X="$(case a in a) echo ]] esac ;; b) echo '"' ;; esac)"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"dbracket_case_eq_in_and", `echo "$([[ a == a && case == in ]] || echo '"')"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"dbracket_case_eq_in_or", `echo "$([[ a == b || case == in ]] || echo '"')"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"dbracket_case_eq_in_paren", `echo "$([[ ( case == in ) ]] || echo '"')"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"dbracket_case_eq_in_lt", `echo "$([[ a < b && case == in ]] || echo '"')"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"dbracket_case_eq_in_bang", `echo "$([[ a == a && ! case == in ]] && echo '"')"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"dbracket_quoted_close_and_case", `echo "$([[ a == ']]' && case == in ]] || echo '"')"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"dbracket_nospace_open_paren", `echo "$([[(a == a) ]] && echo '"')"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"dbracket_nospace_close_paren", `echo "$([[ (a == a)]] && echo '"')"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"dbracket_comment_with_close", "echo \"$([[ a == a # ]]\n && case == in ]] || echo '\"')\"; sed -i 's/a/b/' main.go", "sed -i", "main.go"},
		{"compound_if_arith_then", `echo "$(if ((1)) then case x in a) echo '"';; esac; fi)"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"compound_if_arith_nospace_then", `echo "$(if ((1))then case x in a) echo '"';; esac; fi)"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"compound_if_dbracket_then", `echo "$(if [[ 1 == 1 ]] then case x in a) echo '"';; esac; fi)"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"compound_if_subshell_then", `echo "$(if (true) then case x in a) echo '"';; esac; fi)"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"compound_if_brace_then", `echo "$(if { true; } then case x in a) echo '"';; esac; fi)"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"compound_while_arith_do", `echo "$(while ((0)) do case x in a) echo '"';; esac; done)"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"compound_while_dbracket_do", `echo "$(while [[ 0 == 1 ]] do case x in a) echo '"';; esac; done)"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"compound_until_arith_do", `echo "$(until ((1)) do case x in a) echo '"';; esac; done)"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"compound_for_arith_do", `echo "$(for (( i=0; i < 1; i++ )) do case x in a) echo '"';; esac; done)"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"compound_for_arith_brace", `echo "$(for (( i=0; i < 1; i++ )) { case x in a) echo '"';; esac; })"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"compound_for_arith_nospace_brace", `echo "$(for (( i=0; i < 1; i++ )){ case x in a) echo '"';; esac; })"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"compound_for_i_do", `echo "$(for i do case x in a) echo '"';; esac; done)"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"compound_select_i_do", `echo "$(select i do case x in a) echo '"';; esac; break; done <<<1)"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"compound_if_else_no_semi", `echo "$(if false; then (true) else case x in a) echo '"';; esac; fi)"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"compound_if_elif_no_semi", `echo "$(if false; then (true) elif case x in a) echo '"';; esac; then true; fi)"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"prefix_time_p_case", `echo "$(time -p case x in a) echo '"' ;; esac)"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"prefix_time_dd_case", `echo "$(time -- case x in a) echo '"' ;; esac)"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"prefix_time_p_dd_case", `echo "$(time -p -- case x in a) echo '"' ;; esac)"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"prefix_time_bang_case", `echo "$(time ! case x in a) echo '"' ;; esac)"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"prefix_bang_time_p_case", `echo "$(! time -p case x in a) echo '"' ;; esac)"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"prefix_coproc_name_case", `echo "$(coproc myp case x in a) echo '"' ;; esac)"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"prefix_coproc_quoted_name_case", `echo "$(coproc "myp" case x in a) echo '"' ;; esac)"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"prefix_coproc_bare_case", `echo "$(coproc case x in a) echo '"' ;; esac)"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"prefix_func_posix", `echo "$(f() case x in a) echo '"' ;; esac)"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"prefix_func_posix_space", `echo "$(f () case x in a) echo '"' ;; esac)"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"prefix_func_posix_space_inside", `echo "$(f( ) case x in a) echo '"' ;; esac)"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"prefix_func_posix_brace", `echo "$(f(){ case x in a) echo '"' ;; esac; })"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"prefix_func_posix_space_brace", `echo "$(f (){ case x in a) echo '"' ;; esac; })"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"prefix_function_kw_case", `echo "$(function f case x in a) echo '"' ;; esac)"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"prefix_function_kw_parens", `echo "$(function f() case x in a) echo '"' ;; esac)"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"prefix_function_kw_space_parens", `echo "$(function f () case x in a) echo '"' ;; esac)"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"prefix_function_kw_brace", `echo "$(function f(){ case x in a) echo '"' ;; esac; })"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"prefix_function_long_name", `echo "$(function my_very_long_func_name() case x in a) echo '"' ;; esac)"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"arith_split_semi_3branch_case", `echo "$( (( (true); case x in a) echo 1 ;; b) echo 2 ;; c) echo '"' ;; esac ) ) )"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"arith_split_and_3branch_case", `echo "$( (( (true) && case x in a) echo 1 ;; b) echo 2 ;; c) echo '"' ;; esac ) ) )"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},
		{"arith_case_var_assign_control", `echo "$( (( case = in )); echo '"' )"; sed -i 's/a/b/' main.go`, "sed -i", "main.go"},

		// POSIX \<LF> line continuations
		{"lc_dq_cmdsubst", "echo \"$\\\n(echo '\"')\"; sed -i 's/a/b/' main.go", "sed -i", "main.go"},
		{"lc_dq_param", "echo \"$\\\n{UNSET:-'a\\\"b'}\"; sed -i 's/a/b/' main.go", "sed -i", "main.go"},
		{"lc_arith_open", "echo $(\\\n(1 << 2))\nsed -i 's/a/b/' main.go", "sed -i", "main.go"},
		{"lc_arith_close", "echo $(( 1 << 2 )\\\n)\nsed -i 's/a/b/' main.go", "sed -i", "main.go"},
		{"lc_arith_cmd_open", "(\\\n( 1 << 2 ))\nsed -i 's/a/b/' main.go", "sed -i", "main.go"},
		{"lc_ansic_flag", "sed $\\\n'-i' 's/a/b/' main.go", "sed -i", "main.go"},
		{"lc_locale_dq_empty", "sed -i $\\\n\"\" 's/a/b/' main.go", "sed -i", "main.go"},
		{"lc_heredoc_op", "cat <\\\n<EOF\n'\nEOF\nsed -i 's/a/b/' main.go", "sed -i", "main.go"},
		{"lc_heredoc_dash", "cat <<\\\n-EOF\n\t'\n\tEOF\nsed -i 's/a/b/' main.go", "sed -i", "main.go"},
		{"lc_heredoc_after_op", "cat <<\\\nEOF\n'\nEOF\nsed -i 's/a/b/' main.go", "sed -i", "main.go"},
		{"lc_heredoc_space_after_op", "cat <<\\\n EOF\n'\nEOF\nsed -i 's/a/b/' main.go", "sed -i", "main.go"},
		{"lc_heredoc_after_dash", "cat <<-\\\nEOF\n'\n\tEOF\nsed -i 's/a/b/' main.go", "sed -i", "main.go"},
		{"lc_heredoc_mid_delim", "cat <<E\\\nOF\n'\nEOF\nsed -i 's/a/b/' main.go", "sed -i", "main.go"},
		{"lc_heredoc_ansic_delim", "cat <<$\\\n'EOF'\n'\nEOF\nsed -i 's/a/b/' main.go", "sed -i", "main.go"},
		{"lc_heredoc_locale_delim", "cat <<$\\\n\"EOF\"\n'\nEOF\nsed -i 's/a/b/' main.go", "sed -i", "main.go"},
		{"lc_case_kw", "echo \"$(ca\\\nse x in a) echo '\"' ;; esac)\"; sed -i 's/a/b/' main.go", "sed -i", "main.go"},
		{"lc_in_kw", "echo \"$(case x i\\\nn a) echo '\"' ;; esac)\"; sed -i 's/a/b/' main.go", "sed -i", "main.go"},
		{"lc_dsemi_esac_kw", "echo \"$(case x in a) echo '\"' ;\\\n; b) true ;; es\\\nac)\"; sed -i 's/a/b/' main.go", "sed -i", "main.go"},
		{"lc_heredoc_in_cmdsubst", "echo \"$(cat <<E\\\nOF\n)\nEOF\n)\"; sed -i 's/a/b/' main.go", "sed -i", "main.go"},
		{"lc_ampgt_redir", "echo hi &\\\n>main.go", "a redirection", "main.go"},
		{"lc_gtamp1_redir", "echo hi >\\\n&1 > main.go", "a redirection", "main.go"},
	}
	for _, tc := range singleCases {
		t.Run("single_"+tc.name, func(t *testing.T) {
			got := FileWritesInCommand(tc.cmd)
			if len(got) != 1 || got[0].How != tc.wantHow || got[0].Target != tc.wantTgt {
				t.Fatalf("FileWritesInCommand(%q) = %+v, want [{How:%q Target:%q}]", tc.cmd, got, tc.wantHow, tc.wantTgt)
			}
		})
	}

	// 3. Multi-target cases.
	multiCases := []struct {
		name    string
		cmd     string
		wantTgt []string
	}{
		{"nested_subshells_2", `((echo a > a.go); (echo b > main.go))`, []string{"a.go", "main.go"}},
		{"nested_subshells_3", `(((echo a > a.go); echo b > b.go); echo c > c.go)`, []string{"a.go", "b.go", "c.go"}},
		{"subshell_then_arith_then_sed", `((echo a > a.go); (( 1 << 2 )); sed -i 's/a/b/' main.go)`, []string{"a.go", "main.go"}},
		{"redir_gt1_gtout", `echo HIT >1>out.txt`, []string{"1", "out.txt"}},
	}
	for _, tc := range multiCases {
		t.Run("multi_"+tc.name, func(t *testing.T) {
			got := FileWritesInCommand(tc.cmd)
			if len(got) != len(tc.wantTgt) {
				t.Fatalf("FileWritesInCommand(%q) = %+v, want %d writes %v", tc.cmd, got, len(tc.wantTgt), tc.wantTgt)
			}
			for i, want := range tc.wantTgt {
				if got[i].Target != want {
					t.Errorf("write[%d].Target = %q, want %q", i, got[i].Target, want)
				}
			}
		})
	}

	// 4. Zero-target controls (must NOT false-positive).
	zeroCases := []struct {
		name string
		cmd  string
	}{
		{"arith_gt_rollback", `(( echo > b ))`},
		{"redir_2gtamp1", `echo HIT 2>&1`},
		{"redir_gtamp2", `echo HIT >&2`},
		{"redir_gtamp_space_1", `echo HIT >& 1`},
		{"redir_gtamp_quoted_1", `echo HIT >& "1"`},
		{"redir_gtamp_1dash", `echo HIT >&1-`},
		{"redir_gtamp_dash", `echo HIT >&-`},
		{"redir_gtamp_space_dash", `echo HIT >& -`},
		{"redir_2gtamp_file_ambig", `echo HIT 2>&main.go`},
		{"redir_namedfd_gtamp_file_ambig", `echo HIT {fd}>&main.go`},
		{"redir_ampgtgt_append", `echo HIT &>>out.txt`},
		{"redir_bare_ltgt_stdin", `echo HIT <>out.txt`},
		{"dq_tmpdir_scratch", `echo hi > "${TMPDIR}/scratch.txt"`},
		// RFC 2279: $'\uD800' is non-empty 3 bytes, not empty BSD backup "", so sed -i $'\uD800' 's/a/b/' main.go
		// has 3 positional args (not 1 file); verify surrogate is not collapsed to "".
		{"sed_surrogate_not_empty_backup", `sed -i $'\uD800' 's/a/b/' main.go`},
	}
	for _, tc := range zeroCases {
		t.Run("zero_"+tc.name, func(t *testing.T) {
			if got := FileWritesInCommand(tc.cmd); len(got) != 0 {
				t.Fatalf("FileWritesInCommand(%q) = %+v, want none", tc.cmd, got)
			}
		})
	}

	// 5. Quote-aware FilesShownByCat with \<LF> continuations and real-newline rejections.
	for _, tc := range []struct {
		name string
		cmd  string
		want []string
	}{
		{"dq_linecont_cat", "\"c\\\nat\" main.go", []string{"main.go"}},
		{"unquoted_linecont_cat", "c\\\nat main.go", []string{"main.go"}},
		{"dq_linecont_file", "cat \"ma\\\nin.go\"", []string{"main.go"}},
		{"escaped_bs_then_nl_reject", "\"c\\\\\nat\" main.go", nil},
		{"sq_nl_reject", "cat 'a\\\nb'", nil},
		{"multiline_reject", "cat a.go\ncat b.go", nil},
		{"crlf_noncont_reject", "\"c\\\r\nat\" main.go", nil},
	} {
		t.Run("cat_"+tc.name, func(t *testing.T) {
			_, got := FilesShownByCat(tc.cmd)
			if len(got) != len(tc.want) {
				t.Fatalf("FilesShownByCat(%q) = %+v, want %+v", tc.cmd, got, tc.want)
			}
			for i := range tc.want {
				if got[i] != tc.want[i] {
					t.Errorf("file[%d] = %q, want %q", i, got[i], tc.want[i])
				}
			}
		})
	}

	// 6. Direct parseHeredocDelim tests for \<LF> quoting and leading '#'.
	for _, tc := range []struct {
		input      string
		wantDelim  string
		wantQuoted bool
		wantOK     bool
	}{
		{"E\\\nOF\n", "EOF", false, true},
		{"\\\nEOF\n", "EOF", false, true},
		{"\\E\\\nOF\n", "EOF", true, true},
		{"$\\\n'EOF'\n", "EOF", true, true},
		{"$\\\n\"EOF\"\n", "EOF", true, true},
		{"EOF#1\n", "EOF#1", false, true},
		{"#EOF\n", "", false, false},
		{"\\\n\n", "", false, false},
	} {
		delim, _, quoted, ok := parseHeredocDelim(tc.input)
		if ok != tc.wantOK || delim != tc.wantDelim || quoted != tc.wantQuoted {
			t.Errorf("parseHeredocDelim(%q) = (%q, quoted=%v, ok=%v), want (%q, quoted=%v, ok=%v)",
				tc.input, delim, quoted, ok, tc.wantDelim, tc.wantQuoted, tc.wantOK)
		}
	}

	// 7. Direct decodeANSICBytes RFC 2279 1-to-6-byte UTF-8 verification matching live bash 5.2.
	for _, tc := range []struct {
		input string
		want  string
	}{
		{`\uD800`, "\xed\xa0\x80"},
		{`\uDFFF`, "\xed\xbf\xbf"},
		{`\U00110000`, "\xf4\x90\x80\x80"},
		{`\U001FFFFF`, "\xf7\xbf\xbf\xbf"},
		{`\U00200000`, "\xf8\x88\x80\x80\x80"},
		{`\U03FFFFFF`, "\xfb\xbf\xbf\xbf\xbf"},
		{`\U04000000`, "\xfc\x84\x80\x80\x80\x80"},
		{`\U7FFFFFFF`, "\xfd\xbf\xbf\xbf\xbf\xbf"},
		{`\U80000000`, ""},
		{`\U80000000xyz`, "xyz"},
		{`\UFFFFFFFFxyz`, "xyz"},
	} {
		if got := string(decodeANSICBytes(tc.input, nil)); got != tc.want {
			t.Errorf("decodeANSICBytes(%q) = %x, want %x", tc.input, got, tc.want)
		}
	}
}

// µPi: guards O(1) cached cmdSubstIdx against Theta(N^2) stack walks on deeply nested frames
// inside $(...) enclosing newlines or heredoc operators, and verifies heredoc ownership across
// in-place shellScanArith->shellScanCmdSubst and shellScanArithCmd->shellScanSubshell transitions.
func TestParseShellSegmentsEnclosingCmdSubstO1AndArithDemotion(t *testing.T) {
	stressCases := []struct {
		name string
		cmd  string
	}{
		{
			"linear_time_nested_subshells_newlines_4000",
			`echo "$( ` + strings.Repeat("( ", 4000) + strings.Repeat("\n", 4000) + strings.Repeat(") ", 4000) + `)"; sed -i 's/a/b/' main.go`,
		},
		{
			"linear_time_nested_case_newlines_4000",
			`echo "$( ` + strings.Repeat("case x in a) ", 4000) + strings.Repeat("\n", 4000) + strings.Repeat(";; esac ", 4000) + `)"; sed -i 's/a/b/' main.go`,
		},
		{
			"linear_time_nested_subshells_dbracket_newlines_4000",
			`echo "$( ` + strings.Repeat("( ", 4000) + "[[ a == a" + strings.Repeat("\n", 4000) + " ]]" + strings.Repeat(") ", 4000) + `)"; sed -i 's/a/b/' main.go`,
		},
		{
			"linear_time_nested_subshells_heredoc_ops_4000",
			`echo "$( ` + strings.Repeat("( ", 4000) + strings.Repeat("<<E ", 4000) + strings.Repeat(") ", 4000) + `)"; sed -i 's/a/b/' main.go`,
		},
	}
	for _, tc := range stressCases {
		t.Run(tc.name, func(t *testing.T) {
			start := time.Now()
			got := FileWritesInCommand(tc.cmd)
			if d := time.Since(start); d > 2*time.Second {
				t.Fatalf("%s took %v, want < 2s (O(N))", tc.name, d)
			}
			if len(got) != 1 || got[0].How != "sed -i" || got[0].Target != "main.go" {
				t.Fatalf("%s = %+v, want [{How:sed -i Target:main.go}]", tc.name, got)
			}
		})
	}

	// Heredoc ownership after in-place shellScanArith -> shellScanCmdSubst demotions/splits
	// and shellScanArithCmd -> shellScanSubshell splits preserving enclosing cmdSubstIdx.
	heredocCases := []struct {
		name string
		cmd  string
	}{
		{
			"arith_semi_split_heredoc",
			"echo \"$(( (true); cat <<EOF\n)\nEOF\n echo '\"' ))\"; sed -i 's/a/b/' main.go",
		},
		{
			"arith_semi_split_heredoc_quote_inside",
			"echo \"$(( (true); cat <<EOF\n)\n)\n\"\nEOF\n ))\"; sed -i 's/a/b/' main.go",
		},
		{
			"arith_rparen_demote_heredoc",
			"echo \"$(( (true) ); cat <<EOF\n)\nEOF\n echo '\"')\"; sed -i 's/a/b/' main.go",
		},
		{
			"arith_rparen_demote_heredoc_quote_inside",
			"echo \"$(( (true) ); cat <<EOF\n)\n\"\nEOF\n)\"; sed -i 's/a/b/' main.go",
		},
		{
			"arith_case_split_heredoc_quote_inside",
			"echo \"$(( case x in a) cat <<EOF\n)\n)\n\"\nEOF\n;; esac ))\"; sed -i 's/a/b/' main.go",
		},
		{
			"arith_cmd_semi_split_preserves_cmdsubst_idx",
			"echo \"$( cat <<OUTER; (( (true); echo hi\n)\n)\n\"\nOUTER\n )) )\"; sed -i 's/a/b/' main.go",
		},
		{
			"arith_cmd_case_split_preserves_cmdsubst_idx",
			"echo \"$( cat <<OUTER; (( case x in a) echo hi\n)\n)\n\"\nOUTER\n;; esac )) )\"; sed -i 's/a/b/' main.go",
		},
	}
	for _, tc := range heredocCases {
		t.Run(tc.name, func(t *testing.T) {
			got := FileWritesInCommand(tc.cmd)
			if len(got) != 1 || got[0].How != "sed -i" || got[0].Target != "main.go" {
				t.Fatalf("FileWritesInCommand(%q) = %+v, want [{How:sed -i Target:main.go}]", tc.cmd, got)
			}
		})
	}
}
