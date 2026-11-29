package web

import (
	"context"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

type minicardAttachmentSource struct {
	BoardID string `bson:"boardId"`
	CardID  string `bson:"cardId"`
}

func (s *Server) annotateMinicardAttachments(ctx context.Context, sources map[minicardAttachmentSource][]*Card, names, count bool) {
	if len(sources) == 0 {
		return
	}
	cards := bson.A{}
	for source := range sources {
		cards = append(cards, source.CardID)
	}
	cursor, err := s.db.Collection("attachments").Find(ctx,
		bson.M{"meta.cardId": dbIn(cards), "deletedAt": nil},
		options.Find().SetSort(bson.D{{Key: "uploadedAt", Value: 1}, {Key: "_id", Value: 1}}).
			SetProjection(bson.M{"name": 1, "meta.cardId": 1, "meta.boardId": 1}))
	if err != nil {
		return
	}
	defer cursor.Close(ctx)
	for cursor.Next(ctx) {
		var attachment struct {
			Name string                   `bson:"name"`
			Meta minicardAttachmentSource `bson:"meta"`
		}
		if cursor.Decode(&attachment) != nil {
			continue
		}
		for _, card := range sources[attachment.Meta] {
			if count {
				card.MinicardAttachmentCount++
			}
			if names && attachment.Name != "" && len(card.MinicardAttachmentNames) < 5 {
				card.MinicardAttachmentNames = append(card.MinicardAttachmentNames, attachment.Name)
			}
		}
	}
}
