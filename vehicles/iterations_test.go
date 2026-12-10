package vehicles

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/freebeamer/core/pkg/binfile"
	"github.com/freebeamer/core/pkg/calibration"
	"github.com/freebeamer/core/pkg/xdf"
	"github.com/google/uuid"
)

func TestBlobStore(t *testing.T) {
	b, err := NewBlobStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	data := []byte("some calibration bytes")
	st, err := b.Stage(bytes.NewReader(data), 100)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	if st.SHA256 != hex.EncodeToString(sum[:]) || st.Size != int64(len(data)) || !bytes.Equal(st.Bytes, data) {
		t.Fatalf("staged: %+v", st)
	}
	if _, err := b.Read(st.SHA256); !errors.Is(err, ErrBlobMissing) {
		t.Fatalf("readable before commit: %v", err)
	}
	if err := st.Commit(); err != nil {
		t.Fatal(err)
	}
	again, _ := b.Stage(bytes.NewReader(data), 100)
	if err := again.Commit(); err != nil {
		t.Fatalf("committing the same content twice: %v", err)
	}
	if got, err := b.Read(st.SHA256); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("read: %q %v", got, err)
	}
	if left, _ := os.ReadDir(filepath.Join(b.dir, "tmp")); len(left) != 0 {
		t.Fatalf("temporary files left behind: %d", len(left))
	}

	if _, err := b.Stage(bytes.NewReader(make([]byte, 101)), 100); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("over the limit: %v", err)
	}
	if _, err := b.Stage(bytes.NewReader(make([]byte, 100)), 100); err != nil {
		t.Fatalf("exactly the limit: %v", err)
	}
	if _, err := b.Stage(bytes.NewReader(nil), 100); !errors.Is(err, ErrEmptyFile) {
		t.Fatalf("empty: %v", err)
	}
	if _, err := b.Read("../../etc/passwd"); !errors.Is(err, ErrBlobMissing) {
		t.Fatalf("path traversal: %v", err)
	}

	os.WriteFile(b.path(st.SHA256), []byte("tampered"), 0o600)
	if _, err := b.Read(st.SHA256); !errors.Is(err, ErrBlobCorrupt) {
		t.Fatalf("corrupt file served: %v", err)
	}
}

func TestCleanName(t *testing.T) {
	for in, want := range map[string]string{
		"stage1.bin":             "stage1.bin",
		`C:\tunes\stage1.bin`:    "stage1.bin",
		"../../etc/passwd":       "passwd",
		"":                       "fallback",
		"a\"b\r\nc.bin":          "abc.bin",
		"/":                      "fallback",
		strings.Repeat("x", 300): strings.Repeat("x", 255),
	} {
		if got := cleanName(in, "fallback"); got != want {
			t.Errorf("cleanName(%q) = %q, want %q", in, got, want)
		}
	}
}

func stage(t *testing.T, b *BlobStore, data string) *Staged {
	t.Helper()
	st, err := b.Stage(strings.NewReader(data), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func TestStoreIterations(t *testing.T) {
	s := testStore(t)
	b, _ := NewBlobStore(t.TempDir())
	ctx := t.Context()
	garage, tech, other := uuid.New(), uuid.New(), uuid.New()
	v, _ := s.RegisterVehicle(ctx, garage, n55(""), tech)

	if _, err := s.AddIteration(ctx, garage, v.ID, NewIteration{TechnicianID: tech}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("no BIN: %v", err)
	}
	if _, err := s.AddIteration(ctx, garage, v.ID, NewIteration{BIN: stage(t, b, "x"), Definition: stage(t, b, "d"), DefinitionName: "defs.txt", TechnicianID: tech}); !errors.Is(err, ErrUnknownDefinition) {
		t.Fatalf("bad definition name: %v", err)
	}

	first, err := s.AddIteration(ctx, garage, v.ID, NewIteration{BIN: stage(t, b, "stock image"), BINName: "read.bin",
		Definition: stage(t, b, "<XDFFORMAT/>"), DefinitionName: "C:\\defs\\75P9EJ0B.XDF", Notes: " full read ", TechnicianID: tech})
	if err != nil {
		t.Fatal(err)
	}
	if first.Number != 1 || first.Kind != "stock" || first.ParentID != nil || first.TechnicianID == nil || *first.TechnicianID != tech ||
		first.BIN.Name != "read.bin" || first.Definition == nil || first.Definition.Name != "75P9EJ0B.XDF" || first.DefinitionFormat != "xdf" || first.Notes != "full read" {
		t.Fatalf("first: %+v", first)
	}
	if first.ChecksumValid != nil || first.ChecksumProvider != "" || len(first.Warnings) != 1 || !strings.HasPrefix(first.Warnings[0], "checksums not verified") {
		t.Fatalf("unrecognised image should be recorded as unverified: %+v", first)
	}
	if got, err := b.Read(first.BIN.SHA256); err != nil || string(got) != "stock image" {
		t.Fatalf("BIN not stored: %q %v", got, err)
	}

	// The next one defaults to a tune of the latest; another technician.
	second, err := s.AddIteration(ctx, garage, v.ID, NewIteration{BIN: stage(t, b, "stage 1"), TechnicianID: other})
	if err != nil || second.Number != 2 || second.Kind != "tune" || *second.ParentID != first.ID || *second.ParentNumber != 1 ||
		*second.TechnicianID != other || second.Definition != nil || second.BIN.Name != "image.bin" {
		t.Fatalf("second: %+v %v", second, err)
	}
	// Going back to stock: an explicit parent, and the same bytes as #1.
	one := 1
	third, err := s.AddIteration(ctx, garage, v.ID, NewIteration{Kind: "revert", ParentNumber: &one, BIN: stage(t, b, "stock image"), TechnicianID: tech})
	if err != nil || third.Number != 3 || third.Kind != "revert" || *third.ParentNumber != 1 || third.BIN.SHA256 != first.BIN.SHA256 {
		t.Fatalf("third: %+v %v", third, err)
	}
	if !strings.Contains(strings.Join(third.Warnings, "|"), "identical to the parent") {
		t.Fatalf("identical BIN not flagged: %v", third.Warnings)
	}
	var blobs int
	s.pool.QueryRow(ctx, `SELECT count(*) FROM blobs`).Scan(&blobs)
	if blobs != 3 { // stock, xdf, stage 1: the revert reuses stock
		t.Fatalf("blobs: %d", blobs)
	}

	nine := 9
	if _, err := s.AddIteration(ctx, garage, v.ID, NewIteration{ParentNumber: &nine, BIN: stage(t, b, "x"), TechnicianID: tech}); !errors.Is(err, ErrBadParent) {
		t.Fatalf("unknown parent: %v", err)
	}
	other2, _ := s.RegisterVehicle(ctx, garage, n55(""), tech)
	if _, err := s.AddIteration(ctx, garage, other2.ID, NewIteration{ParentNumber: &one, BIN: stage(t, b, "x"), TechnicianID: tech}); !errors.Is(err, ErrBadParent) {
		t.Fatalf("parent from another vehicle: %v", err)
	}
	if _, err := s.AddIteration(ctx, garage, other2.ID, NewIteration{Kind: "stage9", BIN: stage(t, b, "x"), TechnicianID: tech}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad kind: %v", err)
	}
	if _, err := s.AddIteration(ctx, uuid.New(), v.ID, NewIteration{BIN: stage(t, b, "x"), TechnicianID: tech}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("other garage uploads: %v", err)
	}
	if _, err := s.Iterations(ctx, uuid.New(), v.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("other garage lists: %v", err)
	}

	list, err := s.Iterations(ctx, garage, v.ID)
	if err != nil || len(list) != 3 || list[0].Number != 1 || list[2].Number != 3 {
		t.Fatalf("list: %+v %v", list, err)
	}
	if !strings.Contains(strings.Join(list[2].Warnings, "|"), "identical to the parent") {
		t.Fatalf("list warnings: %v", list[2].Warnings)
	}

	s.ArchiveVehicle(ctx, garage, v.ID, tech)
	if _, err := s.AddIteration(ctx, garage, v.ID, NewIteration{BIN: stage(t, b, "x"), TechnicianID: tech}); !errors.Is(err, ErrArchived) {
		t.Fatalf("upload to archived vehicle: %v", err)
	}
	if list, _ := s.Iterations(ctx, garage, v.ID); len(list) != 3 {
		t.Fatal("archived vehicle's iterations must stay readable")
	}
}

type upload struct {
	bin, binName, def, defName string
	fields                     map[string]string
}

func (h *harness) upload(path, bearer string, u upload, out any) int {
	h.t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	for k, v := range u.fields {
		mw.WriteField(k, v)
	}
	if u.bin != "" {
		fw, _ := mw.CreateFormFile("bin", u.binName)
		io.WriteString(fw, u.bin)
	}
	if u.def != "" {
		fw, _ := mw.CreateFormFile("definition", u.defName)
		io.WriteString(fw, u.def)
	}
	mw.Close()
	req, _ := http.NewRequest("POST", h.srv.URL+path, &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+bearer)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	if out != nil {
		json.NewDecoder(resp.Body).Decode(out)
	}
	return resp.StatusCode
}

func (h *harness) download(path, bearer string) (int, http.Header, []byte) {
	h.t.Helper()
	req, _ := http.NewRequest("GET", h.srv.URL+path, nil)
	req.Header.Set("Authorization", "Bearer "+bearer)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, data
}

func TestHTTPIterations(t *testing.T) {
	h := newHarness(t)
	garage, techID := uuid.New(), uuid.New()
	tech := h.token(garage, techID, technicianRights)
	viewer := h.token(garage, uuid.New(), viewerRights)
	noMaps := h.token(garage, uuid.New(), []string{"vehicles.read"})
	outsider := h.token(uuid.New(), uuid.New(), technicianRights)
	v, _ := h.store.RegisterVehicle(t.Context(), garage, n55(""), techID)
	base := "/v1/vehicles/" + v.ID.String() + "/iterations"

	stock := upload{bin: "stock bytes", binName: "read.bin", def: "<XDFFORMAT/>", defName: "75P9EJ0B.xdf", fields: map[string]string{"notes": "full read"}}
	if code := h.upload(base, viewer, stock, nil); code != 403 {
		t.Fatalf("viewer uploads: %d", code)
	}
	var it Iteration
	if code := h.upload(base, tech, stock, &it); code != 201 || it.Number != 1 || it.Kind != "stock" || *it.TechnicianID != techID || it.Definition == nil {
		t.Fatalf("upload: %d %+v", code, it)
	}
	var e errorBody
	if code := h.upload(base, tech, upload{fields: map[string]string{"notes": "no file"}}, &e); code != 400 {
		t.Fatalf("no BIN: %d %+v", code, e)
	}
	if code := h.upload(base, tech, upload{bin: "x", fields: map[string]string{"colour": "red"}}, &e); code != 400 {
		t.Fatalf("unknown field: %d %+v", code, e)
	}
	if code := h.upload(base, tech, upload{bin: "x", fields: map[string]string{"parent": "one"}}, &e); code != 400 {
		t.Fatalf("bad parent: %d %+v", code, e)
	}
	if code := h.upload(base, tech, upload{bin: "x", def: "y", defName: "defs.ods"}, &e); code != 400 {
		t.Fatalf("bad definition: %d %+v", code, e)
	}
	if code := h.do("POST", base, tech, map[string]string{"bin": "x"}, &e); code != 415 {
		t.Fatalf("JSON upload: %d", code)
	}
	if code := h.upload(base, outsider, stock, nil); code != 404 {
		t.Fatalf("other garage uploads: %d", code)
	}
	if code := h.upload(base, tech, upload{bin: "tuned bytes", binName: "stage1.bin", fields: map[string]string{"parent": "1"}}, &it); code != 201 || it.Number != 2 || *it.ParentNumber != 1 {
		t.Fatalf("second: %d %+v", code, it)
	}

	var list struct{ Iterations []Iteration }
	if code := h.do("GET", base, viewer, nil, &list); code != 200 || len(list.Iterations) != 2 {
		t.Fatalf("list: %d %+v", code, list)
	}
	if code := h.do("GET", base, noMaps, nil, nil); code != 403 {
		t.Fatalf("list without maps.read: %d", code)
	}
	if code := h.do("GET", base+"/2", viewer, nil, &it); code != 200 || it.BIN.Name != "stage1.bin" {
		t.Fatalf("get: %d %+v", code, it)
	}
	for _, p := range []string{base + "/3", base + "/0", base + "/x", base + "/2/definition"} {
		if code, _, _ := h.download(p, viewer); code != 404 {
			t.Fatalf("%s: %d", p, code)
		}
	}

	code, hdr, data := h.download(base+"/1/bin", viewer)
	if code != 200 || string(data) != "stock bytes" || hdr.Get("X-Content-SHA256") == "" {
		t.Fatalf("download BIN: %d %q", code, data)
	}
	if _, params, _ := mime.ParseMediaType(hdr.Get("Content-Disposition")); params["filename"] != "read.bin" {
		t.Fatalf("file name: %q", hdr.Get("Content-Disposition"))
	}
	if code, _, data := h.download(base+"/1/definition", viewer); code != 200 || string(data) != "<XDFFORMAT/>" {
		t.Fatalf("download definition: %d %q", code, data)
	}
	if code, _, _ := h.download(base+"/1/bin", outsider); code != 404 {
		t.Fatalf("other garage downloads: %d", code)
	}

	// A file changed on disk is refused, not served.
	os.WriteFile(h.blobs.path(it.BIN.SHA256), []byte("bit rot"), 0o600)
	if code, _, _ := h.download(base+"/2/bin", viewer); code != 500 {
		t.Fatalf("corrupt file: %d", code)
	}
}

// TestInspectRealImage runs core's identification and MEVD17.2.6
// checksum verification on a real stock read. The image is not in this
// repository: point FREEBEAMER_MEVD_FIXTURE_DIR at a directory holding
// 00000FEF81A001_original.bin and 00000FEF81A001.xdf (core's private
// test fixtures).
func TestInspectRealImage(t *testing.T) {
	dir := os.Getenv("FREEBEAMER_MEVD_FIXTURE_DIR")
	if dir == "" {
		t.Skip("FREEBEAMER_MEVD_FIXTURE_DIR not set")
	}
	image, err := os.ReadFile(filepath.Join(dir, "00000FEF81A001_original.bin"))
	if err != nil {
		t.Fatal(err)
	}
	in := Inspect(image)
	if in.ChecksumProvider != "bosch.mevd17.2.6.75P9EJ0B" || in.ChecksumValid == nil || !*in.ChecksumValid {
		t.Fatalf("stock image: %+v", in)
	}
	t.Logf("stock: %s; identified %q %v (%s)", in.ChecksumSummary, in.Family, in.Software, in.Confidence)

	// A tune that changes a calibration value without fixing the
	// checksums, made the same way core's own provider test does.
	binPath := filepath.Join(t.TempDir(), "original.bin")
	os.WriteFile(binPath, image, 0o600)
	loaded, err := binfile.Load(binPath)
	if err != nil {
		t.Fatal(err)
	}
	definition, err := xdf.ImportMapDefinition(filepath.Join(dir, "00000FEF81A001.xdf"))
	if err != nil {
		t.Fatal(err)
	}
	parameter, err := calibration.FindParameter(definition, "Performance gauge scaling")
	if err != nil {
		t.Fatal(err)
	}
	decoder, err := calibration.New(definition, loaded)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decoder.SetCell(*parameter, 0, 0, 1.2); err != nil {
		t.Fatal(err)
	}
	in = Inspect(loaded.Bytes())
	if in.ChecksumProvider != "bosch.mevd17.2.6.75P9EJ0B" || in.ChecksumValid == nil || *in.ChecksumValid || !strings.Contains(in.ChecksumSummary, "10 of 11") {
		t.Fatalf("uncorrected tune not reported: %+v", in)
	}
	t.Logf("damaged: %s", in.ChecksumSummary)
}
