package web

import (
	"archive/zip"
	"bytes"
	"context"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"golang.org/x/image/bmp"
	"golang.org/x/image/tiff"
)

// A board's Excel export with Card details, WeKan's default
// (ExporterExcelBoard.js): the board's title, members and dates, a gray
// heading a swimlane and a list, and every card in the card layout - its
// sections, a checklist's progress, a dropdown's name, an attached picture -
// with dates in the reader's format and zone; the selection leaves sections
// out; a board with admin-only custom fields is exported by its admins only.
func TestExcelExportCardDetails(t *testing.T) {
	w := newTestWeKan(t)
	w.s.FilesDir = filepath.Join(t.TempDir(), "files")
	ctx := context.Background()
	ann := w.seedUser(t, "ann", "pw")
	bob := w.seedUser(t, "bob", "pw")
	a, bt := login(t, w, "ann"), login(t, w, "bob")
	b := newRESTBoard(t, w, a, "Kanban")
	setMember(t, w, b.ID, Member{UserID: bob.ID, IsActive: true})
	due := time.Date(2026, 10, 10, 21, 30, 0, 0, time.UTC)
	_, _ = w.db.Collection("customFields").InsertOne(ctx, bson.M{"_id": "fieldPriority01", "boardIds": bson.A{b.ID}, "name": "Priority", "type": "dropdown", // inserted, not a filter
		"settings": bson.M{"dropdownItems": bson.A{bson.M{"_id": "itemHigh000001", "name": "High"}}}})
	_, _ = w.db.Collection("cards").UpdateOne(ctx, bson.M{"_id": b.Card}, bson.M{"$set": bson.M{"title": "Write the plan",
		"description": "**Bold** plan", "dueAt": due, "members": bson.A{ann.ID},
		"customFields": bson.A{bson.M{"_id": "fieldPriority01", "value": "itemHigh000001"}}}})
	_, _ = w.db.Collection("checklists").InsertOne(ctx, bson.M{"_id": "checklistAAAA01", "cardId": b.Card, "boardId": b.ID, "title": "Steps", "sort": 0.0}) // inserted, not a filter
	for i, done := range []bool{true, false} {
		_, _ = w.db.Collection("checklistItems").InsertOne(ctx, bson.M{"_id": "itemAAAAAAAAA0" + string(rune('1'+i)), "checklistId": "checklistAAAA01", // inserted, not a filter
			"cardId": b.Card, "title": []string{"First", "Second"}[i], "isFinished": done, "sort": float64(i)})
	}
	call(t, "POST", w.srv.URL+"/api/boards/"+b.ID+"/cards/"+b.Card+"/comments", a, `{"comment":"A *remark*"}`, nil)
	var picture bytes.Buffer
	sample := image.NewNRGBA(image.Rect(0, 0, 1, 1))
	sample.SetNRGBA(0, 0, color.NRGBA{B: 255, A: 255})
	if err := png.Encode(&picture, sample); err != nil {
		t.Fatal(err)
	}
	embeddedPNG := picture.Bytes()
	if err := os.MkdirAll(w.s.attachmentsDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(w.s.attachmentsDir(), "attachPicture01"), embeddedPNG, 0o644); err != nil {
		t.Fatal(err)
	}
	_, _ = w.db.Collection("attachments").InsertOne(ctx, bson.M{"_id": "attachPicture01", "name": "photo.png", "type": "image/png", // inserted, not a filter
		"size": int64(len(embeddedPNG)), "userId": ann.ID, "meta": bson.M{"boardId": b.ID, "cardId": b.Card}})
	get := func(query, token string) (int, []byte) {
		req, _ := http.NewRequest("GET", w.srv.URL+"/api/boards/"+b.ID+"/exportExcel"+query, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		res, err := testClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		data, _ := io.ReadAll(res.Body)
		return res.StatusCode, data
	}
	texts := func(data []byte) string {
		sheets, err := readXlsxValues(data)
		if err != nil || len(sheets) != 1 {
			t.Fatalf("one sheet: %v", err)
		}
		var out []string
		for _, row := range sheets[0].Rows {
			for _, c := range row {
				if s := sheetCellString(sheetCellValue(c)); s != "" {
					out = append(out, s)
				}
			}
		}
		return strings.Join(out, "\n")
	}
	code, data := get("?dateFormat=DD-MM-YYYY&tz=Europe/Helsinki", a)
	if code != 200 {
		t.Fatalf("the export: %d %s", code, data)
	}
	all := texts(data)
	for _, want := range []string{"Kanban", "Members:", "Swimlane: Default", "List: L (1)", "Write the plan", "Board:", "Due:",
		"Description", "Bold plan", "Priority:", "High", "Checklists", "Steps", "1/2", "[x] First", "[ ] Second",
		"Comments", "ann: A remark", "Attachments", "photo.png", "Uploaded At"} {
		if !strings.Contains(all, want) {
			t.Errorf("the export has %q:\n%s", want, all)
		}
	}
	// The comment's date in the reader's format and zone: no " UTC".
	if strings.Contains(all, " UTC") || !strings.Contains(all, "-"+time.Now().UTC().Format("2006")+" ") {
		t.Errorf("dates in DD-MM-YYYY, Helsinki time:\n%s", all)
	}
	if strings.Contains(all, "itemHigh000001") {
		t.Error("negative: a dropdown is its item's name, not its id")
	}
	if string(mustUnzip(t, data, "xl/media/image1.png")) != string(embeddedPNG) {
		t.Error("the picture is embedded")
	}
	// Without a zone, UTC and saying so.
	if _, data = get("", a); !strings.Contains(texts(data), " UTC") {
		t.Error("UTC, said")
	}
	// The selection: no comments, no board header.
	_, data = get("?fields=card-details,labels,people,board-info,dates,description,checklists", a)
	// No board header: the swimlane straight under the title.
	if s := texts(data); strings.Contains(s, "ann: A remark") || !strings.HasPrefix(s, "Kanban\nSwimlane: Default\n") || !strings.Contains(s, "Steps") {
		t.Errorf("negative: the selection leaves comments and the header out:\n%s", s)
	}
	// adminOnlyCustomFields: a board with an admin-only field, its admins only.
	_, _ = w.db.Collection("customFields").InsertOne(ctx, bson.M{"_id": "fieldSecret0001", "boardIds": bson.A{b.ID}, "name": "Salary", "type": "text", "adminOnly": true}) // inserted, not a filter
	if code, _ := get("", bt); code != 403 {
		t.Errorf("negative: a member who is not an admin: %d", code)
	}
	if code, _ := get("?fields=description", bt); code != 403 {
		t.Errorf("negative: nor the table: %d", code)
	}
	if code, _ := get("", a); code != 200 {
		t.Errorf("the board's admin: %d", code)
	}
}

// A card's own Excel export, as ExporterExcelCard writes it: the card in
// its layout from row 1, on a sheet named for it ("/" and the rest as
// "-"), no board header and no headings; an archived card exports too; a
// board with admin-only custom fields, its admins only.
func TestExcelExportCard(t *testing.T) {
	w := newTestWeKan(t)
	ctx := context.Background()
	w.seedUser(t, "ann", "pw")
	bob := w.seedUser(t, "bob", "pw")
	a, bt := login(t, w, "ann"), login(t, w, "bob")
	b := newRESTBoard(t, w, a, "Kanban")
	setMember(t, w, b.ID, Member{UserID: bob.ID, IsActive: true})
	_, _ = w.db.Collection("cards").UpdateOne(ctx, bson.M{"_id": b.Card}, bson.M{"$set": bson.M{"title": "Plan a/b: c?", "description": "The *plan*", "archived": true}})
	get := func(token string) (int, []byte) {
		req, _ := http.NewRequest("GET", w.srv.URL+"/api/boards/"+b.ID+"/lists/"+b.List+"/cards/"+b.Card+"/exportExcel", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		res, err := testClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		data, _ := io.ReadAll(res.Body)
		return res.StatusCode, data
	}
	code, data := get(a)
	sheets, err := readXlsxValues(data)
	if code != 200 || err != nil || len(sheets) != 1 {
		t.Fatalf("the card's workbook: %d %v", code, err)
	}
	if sheets[0].Name != "Plan a-b- c-" {
		t.Errorf("the sheet is named for the card: %q", sheets[0].Name)
	}
	if got := sheetCellString(sheetCellValue(sheets[0].Rows[0][0])); got != "Plan a/b: c?" {
		t.Errorf("the card's title in A1: %q", got)
	}
	var all []string
	for _, row := range sheets[0].Rows {
		for _, c := range row {
			all = append(all, sheetCellString(sheetCellValue(c)))
		}
	}
	text := strings.Join(all, "\n")
	if !strings.Contains(text, "Description") || !strings.Contains(text, "The plan") || strings.Contains(text, "Swimlane: Default") || strings.Contains(text, "Members:\nann\nCreated at:") {
		t.Errorf("the card in its layout, no board header or headings:\n%s", text)
	}
	_, _ = w.db.Collection("customFields").InsertOne(ctx, bson.M{"_id": "fieldSecret0001", "boardIds": bson.A{b.ID}, "name": "Salary", "type": "text", "adminOnly": true}) // inserted, not a filter
	if code, _ := get(bt); code != 403 {
		t.Errorf("negative: not an admin: %d", code)
	}
	if code, _ := get(a); code != 200 {
		t.Errorf("the admin: %d", code)
	}
}

func TestExcelExportThumbnailAttachments(t *testing.T) {
	w := newTestWeKan(t)
	w.s.FilesDir = t.TempDir()
	w.seedUser(t, "ann", "pw")
	token := login(t, w, "ann")
	board := newRESTBoard(t, w, token, "Pictures")
	ctx := context.Background()
	if err := os.MkdirAll(w.s.attachmentsDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	cursor := bitmapIcon(32, nil, []byte{0, 0, 255, 128, 255, 0, 0, 255}, nil)
	wrongCursor := bytes.Clone(cursor)
	cursor[2] = 2
	var gifData, tiffData bytes.Buffer
	opaque := image.NewNRGBA(image.Rect(0, 0, 1, 1))
	opaque.SetNRGBA(0, 0, color.NRGBA{G: 200, A: 255})
	if err := gif.Encode(&gifData, opaque, nil); err != nil {
		t.Fatal(err)
	}
	translucent := image.NewNRGBA(image.Rect(0, 0, 1, 1))
	translucent.SetNRGBA(0, 0, color.NRGBA{G: 200, A: 128})
	if err := tiff.Encode(&tiffData, translucent, nil); err != nil {
		t.Fatal(err)
	}
	var pngData, jpegData, bmpData bytes.Buffer
	if err := png.Encode(&pngData, translucent); err != nil {
		t.Fatal(err)
	}
	if err := jpeg.Encode(&jpegData, opaque, nil); err != nil {
		t.Fatal(err)
	}
	if err := bmp.Encode(&bmpData, opaque); err != nil {
		t.Fatal(err)
	}
	for i, fixture := range []struct {
		name, mediaType, scope string
		data                   []byte
	}{
		{"alpha.pam", "application/octet-stream", board.ID, []byte(pamSample)},
		{"sample.WBMP", "application/octet-stream", board.ID, []byte{0, 0, 2, 1, 128}},
		{"sample.PFM", "application/octet-stream", board.ID, []byte(pfmSample)},
		{"broken.pfm", "image/x-portable-floatmap", board.ID, []byte(pfmSample[:len(pfmSample)-1])},
		{"sample.ff", "image/farbfeld", board.ID, []byte(farbfeldSample)},
		{"sample.xbm", "application/octet-stream", board.ID, []byte(xbmSample)},
		{"sample.im24", "application/octet-stream", board.ID, sunRasterFixture(1, 1, 24, 1, nil, []byte{0, 0, 255, 0})},
		{"sample.TGA", "application/octet-stream", board.ID, targaFixture(2, 32, 8, 1, 1, 0, 0, 255, 128)},
		{"sample.PCX", "application/octet-stream", board.ID, pcxFixture(2, 1, 1, 1, 0, 2, 0x40, 0)},
		{"sample.QOI", "application/octet-stream", board.ID, qoiFixture(1, 0xff, 100, 200, 40, 128)},
		{"sample.PPM", "application/octet-stream", board.ID, []byte("P6\n2 1\n255\n\xff\x00\x00\x00\x00\xff")},
		{"sample.CUR", "application/octet-stream", board.ID, cursor},
		{"sample.GIF", "application/octet-stream", board.ID, gifData.Bytes()},
		{"sample.TIFF", "application/octet-stream", board.ID, tiffData.Bytes()},
		{"sample.PNG", "application/octet-stream", board.ID, pngData.Bytes()},
		{"sample.JPEG", "application/octet-stream", board.ID, jpegData.Bytes()},
		{"sample.BMP", "application/octet-stream", board.ID, bmpData.Bytes()},
		{"sample.ICO", "application/octet-stream", board.ID, pngIcon(t, translucent)},
		{"broken.png", "application/octet-stream", board.ID, pngData.Bytes()[:8]},
		{"sample.WEBP", "application/octet-stream", board.ID, []byte(losslessWebPSample)},
		{"broken.webp", "application/octet-stream", board.ID, []byte(losslessWebPSample[:26])},
		{"broken.gif", "application/octet-stream", board.ID, []byte("GIF89a")},
		{"broken.tiff", "application/octet-stream", board.ID, []byte("II*\x00")},
		{"truncated.cur", "application/octet-stream", board.ID, cursor[:len(cursor)-1]},
		{"mislabeled.cur", "application/octet-stream", board.ID, wrongCursor},
		{"broken.ras", "image/x-sun-raster", board.ID, sunRasterFixture(1, 1, 8, 2, nil, []byte{128, 2, 1})},
		{"broken.pam", "application/octet-stream", board.ID, []byte("P7\nWIDTH 2\n")},
		{"foreign.pam", "image/x-portable-arbitrarymap", "foreign", []byte(pamSample)},
	} {
		id := "previewAttach" + strconv.Itoa(i)
		if err := os.WriteFile(filepath.Join(w.s.attachmentsDir(), id), fixture.data, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := w.db.Collection("attachments").InsertOne(ctx, bson.M{
			"_id": id, "name": fixture.name, "type": fixture.mediaType, "size": len(fixture.data),
			"meta": bson.M{"boardId": fixture.scope, "cardId": board.Card},
		}); err != nil {
			t.Fatal(err)
		}
	}

	base := w.srv.URL + "/api/boards/" + board.ID
	for _, path := range []string{
		base + "/exportExcel",
		base + "/lists/" + board.List + "/cards/" + board.Card + "/exportExcel",
	} {
		req, err := http.NewRequest("GET", path+"?fields=card-details,attachments", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		res, err := testClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(res.Body)
		res.Body.Close()
		if err != nil || res.StatusCode != 200 {
			t.Fatalf("export %s: %d %v %s", path, res.StatusCode, err, data)
		}
		workbook, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
		if err != nil {
			t.Fatal(err)
		}
		formats := map[string]int{}
		cursorPreviews, pfmPreviews := 0, 0
		for _, file := range workbook.File {
			if !strings.HasPrefix(file.Name, "xl/media/") {
				continue
			}
			preview, format, err := image.Decode(bytes.NewReader(mustUnzip(t, data, file.Name)))
			if err != nil {
				t.Fatalf("preview %s: %v", file.Name, err)
			}
			size := preview.Bounds().Size()
			if format == "jpeg" && size == image.Pt(1, 2) {
				pfmPreviews++
			} else if (size.X != 1 && size.X != 2) || size.Y != 1 {
				t.Fatalf("preview %s: unexpected size %v", file.Name, size)
			}
			if format == "png" && size.X == 2 &&
				color.NRGBAModel.Convert(preview.At(0, 0)) == (color.NRGBA{R: 255, A: 128}) &&
				color.NRGBAModel.Convert(preview.At(1, 0)) == (color.NRGBA{B: 255, A: 255}) {
				cursorPreviews++
			}
			formats[format]++
		}
		if cursorPreviews != 1 {
			t.Fatalf("%s: want one exact cursor preview, got %d", path, cursorPreviews)
		}
		if pfmPreviews != 1 {
			t.Fatalf("%s: want one PFM preview, got %d", path, pfmPreviews)
		}
		if len(formats) != 2 || formats["png"] != 8 || formats["jpeg"] != 10 {
			t.Fatalf("%s: want 8 PNG and 10 JPEG previews, got %v", path, formats)
		}
	}
}
