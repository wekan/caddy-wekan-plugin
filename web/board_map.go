package web

import (
	"math"
	"net/url"
	"strconv"

	"go.mongodb.org/mongo-driver/v2/bson"
)

type boardMapMarker struct {
	ID, Title, X, Y string
}

type boardMapView struct {
	Image, Alt string
	Markers    []boardMapMarker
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

func boardMapData(board bson.M, lanes []lane, lang string) boardMapView {
	view := boardMapView{Alt: tr(lang, "board-view-map")}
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
				if hasX && hasY {
					view.Markers = append(view.Markers, boardMapMarker{card.ID, card.Title, x, y})
				}
			}
		}
	}
	return view
}
