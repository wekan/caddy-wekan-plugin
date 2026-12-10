package web

import (
	"context"
	"slices"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

const (
	forecastWindow         = 180 * 24 * time.Hour
	forecastMinimumSamples = 5
)

type forecastCardInput struct {
	start, created, end, archivedAt, modified, lastActivity time.Time
	archived, complete                                      bool
}

type cardForecast struct {
	p50, p85 time.Time
}

func (c forecastCardInput) open() bool {
	return !c.archived && !c.complete && c.end.IsZero()
}

func (c forecastCardInput) startedAt() time.Time {
	if !c.start.IsZero() {
		return c.start
	}
	return c.created
}

func (c forecastCardInput) finishedAt() time.Time {
	if !c.end.IsZero() {
		return c.end
	}
	if c.archived && !c.archivedAt.IsZero() {
		return c.archivedAt
	}
	if c.complete {
		if !c.modified.IsZero() {
			return c.modified
		}
		return c.lastActivity
	}
	return time.Time{}
}

// cardCycleTimes returns the recent completion samples in milliseconds.
func cardCycleTimes(cards []forecastCardInput, now time.Time) []float64 {
	since := now.Add(-forecastWindow)
	var samples []float64
	for _, card := range cards {
		start, end := card.startedAt(), card.finishedAt()
		if !card.open() && !start.IsZero() && !end.IsZero() && !end.Before(since) && !end.Before(start) {
			samples = append(samples, float64(end.UnixMilli()-start.UnixMilli()))
		}
	}
	return samples
}

func forecastForCard(card forecastCardInput, samples []float64, now time.Time) (cardForecast, bool) {
	start := card.startedAt()
	if !card.open() || start.IsZero() {
		return cardForecast{}, false
	}
	elapsed := float64(max(0, now.UnixMilli()-start.UnixMilli()))
	usable := make([]float64, 0, len(samples))
	for _, sample := range samples {
		if sample >= elapsed {
			usable = append(usable, sample)
		}
	}
	if len(usable) < forecastMinimumSamples {
		return cardForecast{}, false
	}
	p50, _ := quantile(usable, 0.5)
	p85, _ := quantile(usable, 0.85)
	return cardForecast{time.UnixMilli(start.UnixMilli() + int64(p50)), time.UnixMilli(start.UnixMilli() + int64(p85))}, true
}

func forecastInput(doc bson.M) forecastCardInput {
	date := func(key string) time.Time {
		stamp, _ := timeOf(doc[key])
		return stamp
	}
	return forecastCardInput{
		start: date("startAt"), created: date("createdAt"), end: date("endAt"),
		archivedAt: date("archivedAt"), modified: date("modifiedAt"), lastActivity: date("dateLastActivity"),
		archived: doc["archived"] == true, complete: doc["dueComplete"] == true,
	}
}

// forecastSamples reads only completion dates that this board reader is
// permitted to use. Callers share the result across the board's minicards.
func (s *Server) forecastSamples(ctx context.Context, board *Board, viewer *User, now time.Time) []float64 {
	if board == nil || viewer == nil {
		return nil
	}
	since := bson.M{"$gte": now.Add(-forecastWindow)}
	filter := bson.M{"boardId": eq(board.ID), "deletedAt": nil, "$or": bson.A{
		bson.M{"endAt": since},
		bson.M{"archivedAt": since},
		bson.M{"dueComplete": true, "modifiedAt": since},
	}}
	if assignedOnlyOn(board, viewer) {
		filter["assignees"] = eq(viewer.ID)
	}
	cur, err := s.db.Collection("cards").Find(ctx, filter, options.Find().
		SetProjection(bson.M{"startAt": 1, "createdAt": 1, "endAt": 1, "archived": 1, "archivedAt": 1, "dueComplete": 1, "modifiedAt": 1, "dateLastActivity": 1}).
		SetSort(bson.D{{Key: "modifiedAt", Value: -1}}).SetLimit(5000))
	if err != nil {
		return nil
	}
	defer cur.Close(ctx)
	var docs []bson.M
	if cur.All(ctx, &docs) != nil {
		return nil
	}
	cards := make([]forecastCardInput, 0, len(docs))
	for _, doc := range docs {
		cards = append(cards, forecastInput(doc))
	}
	return cardCycleTimes(cards, now)
}

func (s *Server) cardForecasts(ctx context.Context, board *Board, viewer *User, cards []*Card, now time.Time) map[string]cardForecast {
	if viewer == nil {
		return nil
	}
	ids := bson.A{}
	for _, card := range cards {
		if card.Type == "cardType-linkedCard" && validID(card.minicardLinkedID) {
			ids = append(ids, card.minicardLinkedID)
		}
	}
	linked := map[string]bson.M{}
	if len(ids) != 0 {
		cur, err := s.db.Collection("cards").Find(ctx, bson.M{"_id": dbIn(ids), "deletedAt": nil},
			options.Find().SetProjection(bson.M{"boardId": 1, "assignees": 1, "startAt": 1, "createdAt": 1, "endAt": 1, "archived": 1, "dueComplete": 1}))
		if err == nil {
			var docs []bson.M
			if cur.All(ctx, &docs) == nil {
				for _, doc := range docs {
					linked[docString(doc, "_id")] = doc
				}
			}
		}
	}
	boards := map[string]*Board{board.ID: board}
	samples := map[string][]float64{}
	out := map[string]cardForecast{}
	for _, card := range cards {
		source := board
		input := forecastCardInput{created: card.CreatedAt, archived: card.Archived, complete: card.DueComplete}
		if card.EndAt != nil {
			input.end = *card.EndAt
		}
		if card.StartAt != nil {
			input.start = *card.StartAt
		}
		if card.Type == "cardType-linkedCard" {
			doc := linked[card.minicardLinkedID]
			sourceID := docString(doc, "boardId")
			if sourceID == "" {
				continue
			}
			if _, seen := boards[sourceID]; !seen {
				boards[sourceID], _ = s.boardFor(ctx, sourceID, viewer)
			}
			source = boards[sourceID]
			if source == nil || source.Archived || (assignedOnlyOn(source, viewer) && !assignedTo(doc["assignees"], viewer.ID)) {
				continue
			}
			input = forecastInput(doc)
		}
		if !input.open() || input.startedAt().IsZero() {
			continue
		}
		history, loaded := samples[source.ID]
		if !loaded {
			history = s.forecastSamples(ctx, source, viewer, now)
			samples[source.ID] = history
		}
		estimate, _ := forecastForCard(input, history, now)
		out[card.ID] = estimate
	}
	return out
}

func assignedTo(value any, userID string) bool {
	assignees, _ := plain(value).([]any)
	return slices.Contains(assignees, any(userID))
}

func forecastText(lang, p50, p85 string) string {
	label := tr(lang, "forecast-done")
	return strings.NewReplacer("__p50__", p50, "__p85__", p85).Replace(label)
}
