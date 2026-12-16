package web

import (
	"context"
	"encoding/base64"
	"net/mail"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// Rule mail has an explicit SMTP address. Notification email jobs have a
// user identity and different delivery preferences and retention controls.
func (s *Server) drainRuleMail(ctx context.Context) {
	jobs := s.db.Collection("ruleEmailJobs")
	now := time.Now().UTC()
	due := bson.M{"state": "pending", "nextAttemptAt": bson.M{"$lte": now}}
	cur, err := jobs.Find(ctx, due, options.Find().SetSort(bson.D{{Key: "nextAttemptAt", Value: 1}}).SetLimit(10))
	if err != nil {
		return
	}
	defer cur.Close(ctx)
	for cur.Next(ctx) {
		var job struct {
			ID                string `bson:"_id"`
			To, Subject, Text string
			Attempts          int
			Attachments       []struct{ Filename, ContentType, Base64 string }
		}
		if cur.Decode(&job) != nil || job.ID == "" {
			continue
		}
		match := bson.M{"_id": eq(job.ID), "state": "pending", "nextAttemptAt": bson.M{"$lte": now}}
		claimed, err := jobs.UpdateOne(ctx, match, bson.M{"$set": bson.M{"nextAttemptAt": now.Add(10 * time.Minute)}})
		if err != nil || claimed.MatchedCount != 1 {
			continue
		}
		address, err := mail.ParseAddress(job.To)
		var attachments []mailAttachment
		if err == nil && len(job.Attachments) <= ruleMailMaxAttachments {
			total := 0
			for _, file := range job.Attachments {
				if base64.StdEncoding.DecodedLen(len(file.Base64)) > ruleMailMaxAttachmentBytes-total+2 {
					err = errRuleMailDetails
					break
				}
				data, decodeErr := base64.StdEncoding.DecodeString(file.Base64)
				total += len(data)
				if decodeErr != nil || total > ruleMailMaxAttachmentBytes {
					err = errRuleMailDetails
					break
				}
				contentType := file.ContentType
				if !ruleMailContentType.MatchString(contentType) {
					contentType = "application/octet-stream"
				}
				attachments = append(attachments, mailAttachment{
					Filename: ruleMailAttachmentName(file.Filename), ContentType: contentType, Data: data,
				})
			}
		} else if len(job.Attachments) > ruleMailMaxAttachments {
			err = errRuleMailDetails
		}

		state := "failed"
		var next time.Time
		if err == nil && !strings.ContainsAny(job.Subject, "\r\n") {
			err = s.sendMail(ctx, "localhost", mailMessage{To: []string{address.Address}, Subject: job.Subject, Text: job.Text, Attachments: attachments})
			if err == nil {
				state = "sent"
			} else {
				decision := emailRetryDecision(err, "smtp", job.Attempts+1, time.Now().UTC(), 0)
				state, next = decision.state, decision.next
			}
		}
		fields := bson.M{"state": state}
		change := bson.M{"$set": fields, "$inc": bson.M{"attempts": 1}}
		if state == "pending" {
			fields["nextAttemptAt"] = next
		} else {
			fields["finishedAt"] = time.Now().UTC()
			change["$unset"] = bson.M{"subject": "", "text": "", "to": "", "attachments": ""}
		}
		_, _ = jobs.UpdateOne(ctx, bson.M{"_id": eq(job.ID), "state": "pending", "nextAttemptAt": now.Add(10 * time.Minute)}, change)
	}
}
