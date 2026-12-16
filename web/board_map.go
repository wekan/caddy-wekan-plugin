package web

import (
	"bufio"
	"context"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"go.mongodb.org/mongo-driver/v2/bson"
)

type boardMapMarker struct {
	ID, Title, X, Y string
	Editable        bool
}

type boardMapView struct {
	Image, Alt        string
	Markers, Unplaced []boardMapMarker
	Admin             bool
}

func mapCoordinate(value any) (string, bool) {
	n := numberOf(value)
	if raw, ok := value.(string); ok {
		var err error
		n, err = strconv.ParseFloat(raw, 64)
		if err != nil {
			return "", false
		}
	}
	if math.IsNaN(n) || math.IsInf(n, 0) {
		return "", false
	}
	return strconv.FormatFloat(math.Max(0, math.Min(100, n)), 'f', -1, 64), true
}

func (s *Server) boardMapData(ctx context.Context, b *Board, u *User, board bson.M, lanes []lane, lang string) boardMapView {
	view := boardMapView{Alt: tr(lang, "board-view-map"), Admin: u != nil && b.AdminOf(u.ID) && !b.Archived}
	imageID := docString(board, "mapImageAttachmentId")
	if !validID(imageID) {
		return view
	}
	view.Image = "/cdn/storage/attachments/" + url.PathEscape(imageID)
	seen := map[string]bool{}
	for _, lane := range lanes {
		for _, list := range lane.Lists {
			for _, card := range list.Cards {
				if seen[card.ID] || card.Archived {
					continue
				}
				seen[card.ID] = true
				x, hasX := mapCoordinate(card.MapX)
				y, hasY := mapCoordinate(card.MapY)
				editable := b.WritableIn(ctx, s, u, "write", &card)
				marker := boardMapMarker{card.ID, card.Title, x, y, editable}
				if hasX && hasY {
					view.Markers = append(view.Markers, marker)
				} else if editable {
					view.Unplaced = append(view.Unplaced, marker)
				}
			}
		}
	}
	return view
}

func (s *Server) cardMapPositionPage(w http.ResponseWriter, r *http.Request, u *User) {
	ctx := r.Context()
	b, err := s.boardFor(ctx, r.PathValue("board"), u)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	filter := bson.M{"_id": eq(r.PathValue("card")), "boardId": b.ID, "archived": bson.M{"$ne": true}, "deletedAt": nil}
	var card Card
	if err := s.db.Collection("cards").FindOne(ctx, filter).Decode(&card); err != nil {
		http.NotFound(w, r)
		return
	}
	if !b.WritableIn(ctx, s, u, "write", &card) {
		http.Error(w, "Board access forbidden", http.StatusForbidden)
		return
	}
	x, validX := mapCoordinate(strings.TrimSpace(r.FormValue("x")))
	y, validY := mapCoordinate(strings.TrimSpace(r.FormValue("y")))
	if !validX || !validY {
		http.Error(w, "Invalid map position", http.StatusBadRequest)
		return
	}
	px, _ := strconv.ParseFloat(x, 64)
	py, _ := strconv.ParseFloat(y, 64)
	result, err := s.cardsUpdateOne(ctx, u.ID, filter, bson.M{"$set": bson.M{"mapX": px, "mapY": py}})
	if err != nil {
		http.Error(w, "Could not save map position", http.StatusInternalServerError)
		return
	}
	if result.MatchedCount == 0 {
		http.NotFound(w, r)
		return
	}
	s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) boardMapImagePage(w http.ResponseWriter, r *http.Request, u *User) {
	ctx := r.Context()
	b, err := s.boardFor(ctx, r.PathValue("board"), u)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if b.Archived || !b.AdminOf(u.ID) {
		http.Error(w, "Board administration required", http.StatusForbidden)
		return
	}
	filter := bson.M{"_id": eq(b.ID), "archived": bson.M{"$ne": true},
		"members": bson.M{"$elemMatch": bson.M{"userId": u.ID, "isActive": true, "isAdmin": true}}}
	update := bson.M{"$unset": bson.M{"mapImageAttachmentId": ""}}
	if r.URL.Query().Get("remove") != "1" {
		if s.attachmentUploadBlocked(r) {
			http.Error(w, "Uploads are turned off", http.StatusForbidden)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, MaxAttachmentBytes+1<<20)
		file, header, err := r.FormFile("file")
		if err != nil {
			http.Error(w, "A map image is required", http.StatusBadRequest)
			return
		}
		defer file.Close()
		defer r.MultipartForm.RemoveAll()
		input := bufio.NewReader(file)
		head, err := input.Peek(512)
		if err != nil && err != io.EOF {
			http.Error(w, "Could not read map image", http.StatusBadRequest)
			return
		}
		typ := http.DetectContentType(head)
		switch typ {
		case "image/png", "image/jpeg", "image/gif", "image/webp":
		default:
			http.Error(w, "Unsupported map image", http.StatusBadRequest)
			return
		}
		a, err := s.StoreAttachment(r, b, nil, u, header.Filename, typ, input)
		if err != nil {
			http.Error(w, "Could not store map image", http.StatusBadRequest)
			return
		}
		update = bson.M{"$set": bson.M{"mapImageAttachmentId": a.ID}}
	}
	result, err := s.db.Collection("boards").UpdateOne(ctx, filter, update)
	if err != nil {
		http.Error(w, "Could not save map image", http.StatusInternalServerError)
		return
	}
	if result.MatchedCount == 0 {
		http.Error(w, "Board administration required", http.StatusForbidden)
		return
	}
	s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	w.WriteHeader(http.StatusNoContent)
}
