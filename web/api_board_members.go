package web

import (
	"errors"
	"net/http"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func (s *Server) apiBoardMembers(w http.ResponseWriter, r *http.Request, u *User) {
	id := r.PathValue("board")
	if !validID(id) {
		apiError(w, http.StatusNotFound, "Board not found")
		return
	}
	ctx := r.Context()
	var board Board
	err := s.db.Collection("boards").FindOne(ctx, bson.M{"_id": eq(id)}).Decode(&board)
	if errors.Is(err, mongo.ErrNoDocuments) {
		apiError(w, http.StatusNotFound, "Board not found")
		return
	}
	if err != nil {
		apiError(w, http.StatusInternalServerError, err.Error())
		return
	}
	customRoles := map[string]*bool{}
	roleFor := func(member Member) (string, bool, error) {
		role := member.Role()
		reads := member.ReadsWholeBoard()
		custom, _ := member.Rest["customRoleId"].(string)
		if role == "" || member.IsAdmin || custom == "" {
			return role, reads, nil
		}
		capability, cached := customRoles[custom]
		if !cached {
			var doc struct {
				Capabilities struct {
					SeesAllCards bool `bson:"seesAllCards"`
				} `bson:"capabilities"`
			}
			err := s.db.Collection("customBoardRoles").FindOne(ctx, bson.M{"_id": eq(custom)},
				options.FindOne().SetProjection(bson.M{"capabilities.seesAllCards": 1})).Decode(&doc)
			if err == nil {
				capability = &doc.Capabilities.SeesAllCards
			} else if !errors.Is(err, mongo.ErrNoDocuments) {
				return "", false, err
			}
			customRoles[custom] = capability
		}
		if capability != nil {
			return "custom:" + custom, *capability, nil
		}
		return role, reads, nil
	}
	if !u.IsAdmin {
		member := board.member(u.ID)
		if member == nil {
			apiError(w, http.StatusForbidden, "Forbidden")
			return
		}
		_, reads, err := roleFor(*member)
		if err != nil {
			apiError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if !reads {
			apiError(w, http.StatusForbidden, "Forbidden")
			return
		}
	}
	type identity struct {
		Username *string `bson:"username" json:"username"`
		Fullname *string `bson:"-" json:"fullname"`
		Initials *string `bson:"-" json:"initials"`
	}
	type directoryEntry struct {
		identity
		UserID   string  `json:"userId"`
		IsActive bool    `json:"isActive"`
		Role     *string `json:"role"`
	}
	ids := make([]string, 0, len(board.Members))
	for _, m := range board.Members {
		ids = append(ids, queryText(m.UserID))
	}
	users := make(map[string]identity, len(ids))
	in := bson.M{"$in": ids}
	cur, err := s.db.Collection("users").Find(ctx, bson.M{"_id": in},
		options.Find().SetProjection(bson.M{"username": 1, "profile.fullname": 1, "profile.initials": 1}))
	if err == nil {
		var docs []struct {
			ID       string  `bson:"_id"`
			Username *string `bson:"username"`
			Profile  struct {
				Fullname *string `bson:"fullname"`
				Initials *string `bson:"initials"`
			} `bson:"profile"`
		}
		err = cur.All(ctx, &docs)
		for _, doc := range docs {
			users[doc.ID] = identity{doc.Username, doc.Profile.Fullname, doc.Profile.Initials}
		}
	}
	if err != nil {
		apiError(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := make([]directoryEntry, 0, len(board.Members))
	for _, m := range board.Members {
		entry := directoryEntry{identity: users[m.UserID], UserID: m.UserID, IsActive: m.IsActive}
		role, _, err := roleFor(m)
		if err != nil {
			apiError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if role != "" {
			entry.Role = &role
		}
		out = append(out, entry)
	}
	w.Header().Set("Cache-Control", "private, no-store")
	writeJSON(w, http.StatusOK, out)
}
