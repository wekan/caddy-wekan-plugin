package web

import (
	"encoding/base64"
	"fmt"
	"mime"
	"net/url"
	"regexp"
	"strings"
	"time"
)

var mailboxLocalPart = regexp.MustCompile(`[^A-Za-z0-9._-]+`)
var noteLineBreaks = strings.NewReplacer("\r\n", "\n", "\r", "\n")

var mailboxHeaderBreaks = regexp.MustCompile(`[\r\n]+`)

func mailboxHeader(value string) string {
	value = strings.TrimSpace(mailboxHeaderBreaks.ReplaceAllString(value, " "))
	for _, r := range value {
		if r < ' ' || r > '~' {
			if len(value) <= 45 {
				return "=?UTF-8?B?" + base64.StdEncoding.EncodeToString([]byte(value)) + "?="
			}
			return mime.BEncoding.Encode("UTF-8", value)
		}
	}
	return value
}

func noteBody(item extItem, lines []string) string {
	body := outlineCardBody(item)
	if len(lines) == 0 {
		return body
	}
	if body != "" {
		body += "\n"
	}
	return body + strings.Join(lines, "\n")
}

func formatMailbox(d extBoard) string {
	planning := planningLines(d, "", "")
	var out strings.Builder
	message := func(subject, text, author, date, id, parent string, labels []string) {
		stamp := parseISO(date)
		if stamp.IsZero() {
			stamp = time.Unix(0, 0).UTC()
		}
		sender := "wekan@wekan.invalid"
		from := sender
		if author != "" {
			sender = mailboxLocalPart.ReplaceAllString(author, "-") + "@wekan.invalid"
			from = mailboxHeader(author) + " <" + sender + ">"
		}
		fmt.Fprintf(&out, "From %s %s\nFrom: %s\nSubject: %s\nDate: %s\nMessage-ID: <%s>\n", sender,
			stamp.Format("Mon Jan _2 15:04:05 2006"), from, mailboxHeader(subject), stamp.Format(time.RFC1123Z), id)
		if parent != "" {
			fmt.Fprintf(&out, "In-Reply-To: <%s>\nReferences: <%s>\n", parent, parent)
		}
		if len(labels) != 0 {
			names := make([]string, len(labels))
			for i, label := range labels {
				names[i] = strings.Join(strings.Fields(strings.ReplaceAll(label, ",", " ")), " ")
			}
			fmt.Fprintf(&out, "X-Gmail-Labels: %s\n", mailboxHeader(strings.Join(names, ",")))
		}
		out.WriteString("MIME-Version: 1.0\nContent-Type: text/plain; charset=UTF-8\nContent-Transfer-Encoding: 8bit\n\n")
		for _, line := range strings.Split(noteLineBreaks.Replace(text), "\n") {
			if strings.HasPrefix(strings.TrimLeft(line, ">"), "From ") {
				out.WriteByte('>')
			}
			out.WriteString(line + "\n")
		}
		out.WriteByte('\n')
	}
	for _, item := range d.Items {
		base := strings.ReplaceAll(url.PathEscape(item.CardID), "@", "%40")
		id := base + "@wekan.invalid"
		date := item.CreatedAt
		if date == "" {
			date = item.DueAt
		}
		message(item.Title, noteBody(item, planning(item)), item.Creator, date, id, "", item.Labels)
		for i, comment := range item.Comments {
			stamp := comment.Date
			if stamp == "" {
				stamp = date
			}
			message("Re: "+item.Title, comment.Text, comment.Author, stamp,
				fmt.Sprintf("%s.%d@wekan.invalid", base, i+1), id, nil)
		}
	}
	return strings.TrimSuffix(out.String(), "\n")
}

var noteXML = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;")

func escapeNoteXML(value string) string {
	return noteXML.Replace(strings.Map(func(r rune) rune {
		if (r < 32 && r != '\t' && r != '\n' && r != '\r') || r == 0xfffe || r == 0xffff {
			return -1
		}
		return r
	}, value))
}

func formatEvernote(d extBoard, now time.Time) string {
	planning := planningLines(d, "", "")
	const stampFormat = "20060102T150405Z"
	var out strings.Builder
	out.WriteString("<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n" +
		"<!DOCTYPE en-export SYSTEM \"http://xml.evernote.com/pub/evernote-export4.dtd\">\n")
	fmt.Fprintf(&out, "<en-export export-date=\"%s\" application=\"WeKan\" version=\"1\">\n", now.UTC().Format(stampFormat))
	tag := func(name, value string) {
		fmt.Fprintf(&out, "    <%s>%s</%s>\n", name, escapeNoteXML(value), name)
	}
	for _, item := range d.Items {
		out.WriteString("  <note>\n")
		title := item.Title
		if title == "" {
			title = "Untitled"
		}
		if runes := []rune(title); len(runes) > 255 {
			title = string(runes[:255])
		}
		tag("title", title)
		out.WriteString("    <content><![CDATA[<?xml version=\"1.0\" encoding=\"UTF-8\" standalone=\"no\"?>" +
			"<!DOCTYPE en-note SYSTEM \"http://xml.evernote.com/pub/enml2.dtd\"><en-note>")
		for _, line := range strings.Split(noteLineBreaks.Replace(noteBody(item, planning(item))), "\n") {
			if strings.TrimSpace(line) == "" {
				out.WriteString("<div><br/></div>")
			} else {
				fmt.Fprintf(&out, "<div>%s</div>", escapeNoteXML(line))
			}
		}
		for _, check := range item.Checklists {
			fmt.Fprintf(&out, "<div><b>%s</b></div>", escapeNoteXML(check.Title))
			for _, row := range check.Items {
				fmt.Fprintf(&out, "<div><en-todo checked=\"%t\"/>%s</div>", row.Done, escapeNoteXML(row.Title))
			}
		}
		if len(item.Comments) != 0 {
			out.WriteString("<hr/>")
		}
		for _, comment := range item.Comments {
			text := comment.Text
			if comment.Author != "" {
				text = comment.Author + ": " + text
			}
			fmt.Fprintf(&out, "<div>%s</div>", escapeNoteXML(text))
		}
		out.WriteString("</en-note>]]></content>\n")
		if created := parseISO(item.CreatedAt); !created.IsZero() {
			tag("created", created.Format(stampFormat))
			tag("updated", created.Format(stampFormat))
		}
		seen := map[string]bool{}
		for _, name := range append(append([]string(nil), item.Labels...), item.ListTitle) {
			if name != "" && !seen[name] {
				tag("tag", name)
				seen[name] = true
			}
		}
		due := parseISO(item.DueAt)
		if !due.IsZero() || item.Creator != "" {
			out.WriteString("    <note-attributes>")
			if !due.IsZero() {
				fmt.Fprintf(&out, "<reminder-time>%s</reminder-time>", escapeNoteXML(due.Format(stampFormat)))
				if item.DueComplete {
					done := parseISO(item.EndAt)
					if done.IsZero() {
						done = due
					}
					fmt.Fprintf(&out, "<reminder-done-time>%s</reminder-done-time>", escapeNoteXML(done.Format(stampFormat)))
				}
			}
			if item.Creator != "" {
				fmt.Fprintf(&out, "<author>%s</author>", escapeNoteXML(item.Creator))
			}
			out.WriteString("</note-attributes>\n")
		}
		out.WriteString("  </note>\n")
	}
	out.WriteString("</en-export>\n")
	return out.String()
}
