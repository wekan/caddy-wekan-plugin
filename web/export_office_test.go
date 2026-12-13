package web

import (
	"archive/zip"
	"bytes"
	"context"
	"image"
	"image/png"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestExportExcelAndPDF(t *testing.T) {
	w := newTestWeKan(t)
	w.seedUser(t, "ann", "pw")
	bob := w.seedUser(t, "bob", "pw")
	a, bt := login(t, w, "ann"), login(t, w, "bob")
	b := newRESTBoard(t, w, a, "Office (x)")
	get := func(url, token string) (int, string, []byte) {
		req, _ := http.NewRequest("GET", url, nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		res, err := testClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		data, _ := io.ReadAll(res.Body)
		return res.StatusCode, res.Header.Get("Content-Type"), data
	}
	sheet := func(data []byte) string {
		z, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
		if err != nil {
			t.Fatalf("an .xlsx is a ZIP: %v", err)
		}
		names := map[string]string{}
		for _, f := range z.File {
			r, _ := f.Open()
			x, _ := io.ReadAll(r)
			names[f.Name] = string(x)
		}
		for _, part := range []string{"[Content_Types].xml", "_rels/.rels", "xl/workbook.xml", "xl/_rels/workbook.xml.rels"} {
			if _, ok := names[part]; !ok {
				t.Errorf("the workbook has %s", part)
			}
		}
		return names["xl/worksheets/sheet1.xml"]
	}
	boardURL := w.srv.URL + "/api/boards/" + b.ID
	cardURL := boardURL + "/lists/" + b.List + "/cards/" + b.Card

	// With Card details - WeKan's default - the card in the card layout;
	// without it, WeKan's table with its header.
	code, typ, data := get(boardURL+"/exportExcel", a)
	if code != 200 || typ != xlsxType {
		t.Fatalf("excel: %d %s", code, typ)
	}
	if s := sheet(data); !strings.Contains(s, `<t xml:space="preserve">Swimlane: Default</t>`) || !strings.Contains(s, `<t xml:space="preserve">C</t>`) {
		t.Fatalf("the card layout and the card: %s", s)
	}
	code, _, data = get(boardURL+"/exportExcel?fields=description", a)
	if s := sheet(data); code != 200 || !strings.Contains(s, `<t xml:space="preserve">Title</t>`) || !strings.Contains(s, `<t xml:space="preserve">C</t>`) {
		t.Fatalf("WeKan's header and the card: %d %s", code, s)
	}
	code, typ, data = get(boardURL+"/exportPDF", a)
	if code != 200 || typ != "application/pdf" || !bytes.HasPrefix(data, []byte("%PDF-1.4")) || !bytes.HasSuffix(data, []byte("%%EOF")) || len(data) < 200 {
		t.Fatalf("pdf: %d %s %q", code, typ, data[:min(len(data), 20)])
	}
	// WeKan's ExporterBoardPDF: the board's title, escaped, the list's
	// heading, and the card's own title in bold.
	if !bytes.Contains(data, []byte(`(Office \(x\)) Tj`)) || !bytes.Contains(data, []byte("(List: L \\(1\\)) Tj")) || !bytes.Contains(data, []byte("/F2 10 Tf\n(C) Tj")) {
		t.Fatalf("the board title, escaped, and its card: %s", data)
	}
	if code, typ, _ = get(cardURL+"/exportExcel", a); code != 200 || typ != xlsxType {
		t.Fatalf("a card's excel: %d", code)
	}
	if code, typ, _ = get(cardURL+"/exportPDF", a); code != 200 || typ != "application/pdf" {
		t.Fatalf("a card's pdf: %d", code)
	}

	for _, url := range []string{boardURL + "/exportExcel", boardURL + "/exportPDF", cardURL + "/exportPDF"} {
		if code, _, _ = get(url, ""); code != 401 {
			t.Errorf("negative: no token, %s: %d", url, code)
		}
		if code, _, _ = get(url, bt); code != 403 {
			t.Errorf("negative: a non-member, %s: %d", url, code)
		}
	}
	// WeKan's missing board: plain text, with a token or without, and no file.
	for _, path := range []string{"/exportExcel", "/exportPDF", "/lists/" + b.List + "/cards/" + b.Card + "/exportPDF"} {
		for _, token := range []string{a, ""} {
			req, _ := http.NewRequest("GET", w.srv.URL+"/api/boards/nosuchboard00001"+path, nil)
			if token != "" {
				req.Header.Set("Authorization", "Bearer "+token)
			}
			res, err := testClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			data, _ := io.ReadAll(res.Body)
			res.Body.Close()
			if res.StatusCode != 404 || res.Header.Get("Content-Type") != "text/plain; charset=utf-8" || string(data) != "Board not found" || res.Header.Get("Content-Disposition") != "" {
				t.Errorf("negative: a missing board's %s: %d %q %q", path, res.StatusCode, res.Header.Get("Content-Type"), data)
			}
		}
	}
	if code, _, _ = get(boardURL+"/lists/"+b.List+"/cards/nosuchcard000001/exportPDF", a); code != 404 {
		t.Errorf("negative: a card not on the board: %d", code)
	}

	// An assigned-only member: not the whole board, not a card not theirs -
	// only a card assigned to them.
	setMember(t, w, b.ID, Member{UserID: bob.ID, IsActive: true, IsNormalAssignedOnly: true})
	for _, url := range []string{boardURL + "/exportExcel", boardURL + "/exportPDF", cardURL + "/exportExcel", cardURL + "/exportPDF"} {
		if code, _, _ = get(url, bt); code != 403 {
			t.Errorf("negative: assigned-only, %s: %d", url, code)
		}
	}
	_, _ = w.db.Collection("cards").UpdateOne(context.Background(), bson.M{"_id": b.Card}, bson.M{"$set": bson.M{"assignees": bson.A{bob.ID}}})
	if code, _, _ = get(cardURL+"/exportPDF", bt); code != 200 {
		t.Errorf("their own card: %d", code)
	}
	if code, _, _ = get(boardURL+"/exportPDF?authToken="+a, ""); code != 200 {
		t.Errorf("a download link: %d", code)
	}
}

func TestPDFTextEscapes(t *testing.T) {
	if got := pdfText("a(b)c\\d\tä€\x01"); got != "a\\(b\\)c\\\\d    \xe4?" {
		t.Fatalf("%q", got)
	}
}

// A card's PDF has its checklists, ticked or not, and its comments with
// their authors - anonymized when Admin Panel says so.
func TestCardPDFDetails(t *testing.T) {
	w := newTestWeKan(t)
	ann := w.seedUser(t, "annreal", "pw")
	a := login(t, w, "annreal")
	b := newRESTBoard(t, w, a, "PDF")
	ctx := context.Background()
	_, _ = w.db.Collection("checklists").InsertOne(ctx, bson.M{"_id": "pdfchecklist0001", "cardId": b.Card, "title": "Steps", "sort": 0.0})
	_, _ = w.db.Collection("checklistItems").InsertMany(ctx, []any{
		bson.M{"_id": "pdfitem000000001", "checklistId": "pdfchecklist0001", "cardId": b.Card, "title": "Done one", "isFinished": true, "sort": 0.0},
		bson.M{"_id": "pdfitem000000002", "checklistId": "pdfchecklist0001", "cardId": b.Card, "title": "Open one", "isFinished": false, "sort": 1.0}})
	_, _ = w.db.Collection("card_comments").InsertOne(ctx, bson.M{"_id": "pdfcomment000001", "boardId": b.ID, "cardId": b.Card, "userId": ann.ID,
		"text": "Looks good", "createdAt": time.Now()})
	pdf := func() string {
		req, _ := http.NewRequest("GET", w.srv.URL+"/api/boards/"+b.ID+"/lists/"+b.List+"/cards/"+b.Card+"/exportPDF", nil)
		req.Header.Set("Authorization", "Bearer "+a)
		res, err := testClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		data, _ := io.ReadAll(res.Body)
		return string(data)
	}
	got := pdf()
	// WeKan's card document: the checklist with its progress, each item
	// its marker and its words, the comment its author in bold - by full
	// name first, as formatUser has it - and its text.
	for _, want := range []string{"(Steps) Tj", "(1/2) Tj", "([x] ) Tj\n(Done one) Tj", "([ ] ) Tj\n(Open one) Tj", "(ANNREAL: ) Tj\n/F1 10 Tf\n(Looks good) Tj"} {
		if !strings.Contains(got, want) {
			t.Errorf("the card's PDF has %q", want)
		}
	}
	if _, err := w.db.Collection("cards").UpdateOne(ctx, bson.M{"_id": b.Card}, bson.M{"$set": bson.M{"title": "日本語😀"}}); err != nil {
		t.Fatal(err)
	}
	unicode := pdf()
	for _, want := range []string{"/FontFile2", "/ToUnicode", "<0001> <65E5>", "<0002> <672C>", "<0003> <8A9E>", "+UnifontUpper", "/FS ", "<0001> <D83DDE00>"} {
		if !strings.Contains(unicode, want) {
			t.Errorf("the Unicode card PDF lacks %q", want)
		}
	}
	_, _ = w.db.Collection("settings").UpdateOne(ctx, bson.M{}, bson.M{"$set": bson.M{"anonymizeExportUsers": true}})
	if got := pdf(); strings.Contains(strings.ToLower(got), "annreal") {
		t.Error("negative: anonymized, the commenter is not named")
	}
}

func TestOfficeExportCloudAttachmentImage(t *testing.T) {
	if _, err := exec.LookPath("rclone"); err != nil {
		t.Skip("rclone is required")
	}
	var picture bytes.Buffer
	if err := png.Encode(&picture, image.NewRGBA(image.Rect(0, 0, 2, 3))); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "nested"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "nested", "photo.png"), picture.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WEDDY_ATTACHMENT_OBJECT_REMOTES", `{"s3":"officefixture:"}`)
	t.Setenv("RCLONE_CONFIG_OFFICEFIXTURE_TYPE", "alias")
	t.Setenv("RCLONE_CONFIG_OFFICEFIXTURE_REMOTE", root)

	w := newTestWeKan(t)
	w.s.FilesDir = t.TempDir()
	user := w.seedUser(t, "office", "pw")
	token := login(t, w, "office")
	board := newRESTBoard(t, w, token, "Cloud pictures")
	_, err := w.db.Collection("attachments").InsertOne(context.Background(), bson.M{
		"_id": randomID(), "name": "photo.png", "type": "image/png", "size": picture.Len(), "userId": user.ID,
		"meta":     bson.M{"boardId": board.ID, "cardId": board.Card},
		"versions": bson.M{"original": bson.M{"storage": "s3", "path": "nested/photo.png"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	export := func(format string) []byte {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, w.srv.URL+"/api/boards/"+board.ID+"/export"+format, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		res, err := testClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		data, err := io.ReadAll(res.Body)
		if res.StatusCode != http.StatusOK || err != nil {
			t.Fatalf("%s export: %d, %v", format, res.StatusCode, err)
		}
		return data
	}
	workbook := export("Excel")
	archive, err := zip.NewReader(bytes.NewReader(workbook), int64(len(workbook)))
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, file := range archive.File {
		if !strings.HasPrefix(file.Name, "xl/media/") {
			continue
		}
		reader, err := file.Open()
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(reader)
		reader.Close()
		if err != nil {
			t.Fatal(err)
		}
		found = found || bytes.Equal(data, picture.Bytes())
	}
	if !found {
		t.Error("Excel export is missing the original remote image bytes")
	}
	pdf := export("PDF")
	if !bytes.Contains(pdf, []byte("/Subtype /Image")) {
		t.Error("PDF export is missing the remote image object")
	}
}
