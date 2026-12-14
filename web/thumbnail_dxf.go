package web

import (
	"bytes"
	"errors"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"io"
	"math"
	"strconv"
	"strings"
)

func (a Attachment) DXFThumbnail() bool {
	switch thumbnailMIME(&a) {
	case "image/vnd.dxf", "application/dxf", "application/x-dxf", "image/x-dxf":
		return true
	case "", "application/octet-stream":
		return a.Ext() == "dxf"
	}
	return false
}

type dxfPoint struct{ x, y, bulge float64 }

func renderDXFThumbnail(r io.Reader) ([]byte, string, error) {
	const maxBytes = 2 << 20
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	invalid := errors.New("DXF has no readable model geometry")
	if err != nil || len(data) > maxBytes || bytes.IndexByte(data, 0) >= 0 {
		return nil, "", invalid
	}
	lines := strings.Split(strings.TrimSpace(strings.TrimPrefix(string(data), "\ufeff")), "\n")
	if len(lines)%2 != 0 {
		return nil, "", invalid
	}
	var paths [][]dxfPoint
	var vertices []dxfPoint
	points := 0
	section, ended, polyline, closed, paper := false, false, false, false, false
	valid := true
	add := func(path []dxfPoint) {
		if len(path) < 2 || !valid {
			return
		}
		points += len(path)
		for _, p := range path {
			if math.IsNaN(p.x) || math.IsNaN(p.y) || math.Abs(p.x) > 1e15 || math.Abs(p.y) > 1e15 || points > 50000 {
				valid = false
				return
			}
		}
		paths = append(paths, path)
	}
	const turn = 2 * math.Pi
	arc := func(cx, cy, ux, uy, vx, vy, start, sweep float64) {
		steps := max(2, int(math.Ceil(math.Abs(sweep)*64/turn)))
		path := make([]dxfPoint, steps+1)
		for i := range path {
			t := start + sweep*float64(i)/float64(steps)
			path[i] = dxfPoint{cx + ux*math.Cos(t) + vx*math.Sin(t), cy + uy*math.Cos(t) + vy*math.Sin(t), 0}
		}
		add(path)
	}
	addPolyline := func(v []dxfPoint, closed bool) {
		if len(v) < 2 {
			return
		}
		count := len(v) - 1
		if closed {
			count++
		}
		for i := 0; i < count && valid; i++ {
			p, q := v[i], v[(i+1)%len(v)]
			if math.IsNaN(p.bulge) || math.IsInf(p.bulge, 0) {
				valid = false
				return
			}
			if math.Abs(p.bulge) < 1e-8 || (p.x == q.x && p.y == q.y) {
				add([]dxfPoint{p, q})
				continue
			}
			offset := (1/p.bulge - p.bulge) / 4
			cx := (p.x+q.x)/2 - (q.y-p.y)*offset
			cy := (p.y+q.y)/2 + (q.x-p.x)*offset
			arc(cx, cy, p.x-cx, p.y-cy, cy-p.y, p.x-cx, 0, 4*math.Atan(p.bulge))
		}
	}
	parse := func(s string) float64 {
		n, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return math.NaN()
		}
		return n
	}
	for i := 0; i < len(lines) && valid; {
		code := strings.TrimSpace(lines[i])
		entity := strings.TrimSpace(lines[i+1])
		i += 2
		if code == "999" {
			continue
		}
		if code != "0" {
			return nil, "", invalid
		}
		fields := map[string]string{}
		var v, fits []dxfPoint
		for i < len(lines) && strings.TrimSpace(lines[i]) != "0" {
			k, value := strings.TrimSpace(lines[i]), strings.TrimSpace(lines[i+1])
			i += 2
			if _, err := strconv.ParseUint(k, 10, 32); err != nil {
				return nil, "", invalid
			}
			if _, ok := fields[k]; !ok {
				fields[k] = value
			}
			if !section || (entity != "LWPOLYLINE" && entity != "SPLINE") {
				continue
			}
			switch k {
			case "10":
				v = append(v, dxfPoint{parse(value), math.NaN(), 0})
			case "20":
				if len(v) > 0 {
					v[len(v)-1].y = parse(value)
				}
			case "42":
				if len(v) > 0 {
					v[len(v)-1].bulge = parse(value)
				}
			case "11":
				fits = append(fits, dxfPoint{parse(value), math.NaN(), 0})
			case "21":
				if len(fits) > 0 {
					fits[len(fits)-1].y = parse(value)
				}
			}
		}
		if entity == "EOF" {
			ended = true
			break
		}
		if polyline && entity != "VERTEX" && entity != "SEQEND" {
			return nil, "", invalid
		}
		switch entity {
		case "SECTION":
			section = fields["2"] == "ENTITIES"
		case "ENDSEC":
			section = false
		}
		if !section {
			continue
		}
		n := func(k string, fallback float64) float64 {
			if value, ok := fields[k]; ok {
				return parse(value)
			}
			return fallback
		}
		number := func(k string) float64 { return n(k, math.NaN()) }
		flags := int(n("70", 0))
		inPaper := n("67", 0) != 0 || (fields["410"] != "" && !strings.EqualFold(fields["410"], "model"))
		x, y := number("10"), number("20")
		switch entity {
		case "POLYLINE":
			vertices, polyline, closed, paper = nil, true, flags&1 != 0, inPaper || flags&120 != 0
		case "VERTEX":
			if polyline {
				vertices = append(vertices, dxfPoint{x, y, n("42", 0)})
			}
		case "SEQEND":
			if polyline && !paper {
				addPolyline(vertices, closed)
			}
			polyline = false
		}
		if inPaper {
			continue
		}
		switch entity {
		case "LINE":
			add([]dxfPoint{{x, y, 0}, {number("11"), number("21"), 0}})
		case "LWPOLYLINE":
			addPolyline(v, flags&1 != 0)
		case "SPLINE":
			if len(fits) >= 2 {
				v = fits
			}
			add(v)
		case "ARC", "CIRCLE", "ELLIPSE":
			ux, uy, ratio, start, end := number("40"), 0.0, 1.0, 0.0, turn
			if entity == "ARC" {
				start, end = number("50")*math.Pi/180, number("51")*math.Pi/180
			}
			if entity == "ELLIPSE" {
				ux, uy, ratio, start, end = number("11"), number("21"), number("40"), n("41", 0), n("42", turn)
			}
			delta := end - start
			if math.IsNaN(delta) || math.IsInf(delta, 0) || ratio <= 0 || (entity != "ELLIPSE" && ux <= 0) {
				return nil, "", invalid
			}
			sweep := math.Mod(math.Mod(delta, turn)+turn, turn)
			if sweep == 0 {
				sweep = turn
			}
			arc(x, y, ux, uy, -uy*ratio, ux*ratio, start, sweep)
		}
	}
	if !ended || section || polyline || !valid || len(paths) == 0 {
		return nil, "", invalid
	}
	return drawDXFThumbnail(paths)
}

func drawDXFThumbnail(paths [][]dxfPoint) ([]byte, string, error) {
	minX, maxX := math.Inf(1), math.Inf(-1)
	minY, maxY := math.Inf(1), math.Inf(-1)
	for _, path := range paths {
		for _, p := range path {
			minX, maxX = min(minX, p.x), max(maxX, p.x)
			minY, maxY = min(minY, p.y), max(maxY, p.y)
		}
	}
	const center = thumbnailEdge / 2
	scale := (thumbnailEdge - 32) / max(1e-12, max(maxX-minX, maxY-minY))
	img := image.NewRGBA(image.Rect(0, 0, thumbnailEdge, thumbnailEdge))
	draw.Draw(img, img.Bounds(), image.White, image.Point{}, draw.Src)
	for _, path := range paths {
		for i := 1; i < len(path); i++ {
			p, q := path[i-1], path[i]
			steps := max(1, int(math.Ceil(scale*max(math.Abs(q.x-p.x), math.Abs(q.y-p.y)))))
			for j := 0; j <= steps; j++ {
				f := float64(j) / float64(steps)
				x := center + int(math.Round((p.x-(minX+maxX)/2+(q.x-p.x)*f)*scale))
				y := center - int(math.Round((p.y-(minY+maxY)/2+(q.y-p.y)*f)*scale))
				img.SetRGBA(x, y, color.RGBA{34, 49, 63, 255})
			}
		}
	}
	var output bytes.Buffer
	err := png.Encode(&output, img)
	return output.Bytes(), "image/png", err
}
