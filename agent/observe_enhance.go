//go:build linux

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"image/png"
	"math"
	"strconv"
)

// Each row uses the low five bits, leftmost pixel first.
var gridDigits = [10][7]uint8{
	{14, 17, 19, 21, 25, 17, 14},
	{4, 12, 4, 4, 4, 4, 14},
	{14, 17, 1, 2, 4, 8, 31},
	{30, 1, 1, 14, 1, 1, 30},
	{2, 6, 10, 18, 31, 2, 2},
	{31, 16, 16, 30, 1, 1, 30},
	{14, 16, 16, 30, 17, 17, 14},
	{31, 1, 2, 4, 8, 8, 8},
	{14, 17, 17, 14, 17, 17, 14},
	{14, 17, 17, 15, 1, 1, 14},
}

func drawGridLabel(dst *image.RGBA, x, y, value, scale int) {
	digits := strconv.Itoa(value)
	width, height := (len(digits)*6-1)*scale+4, 7*scale+4
	x = max(0, min(x, dst.Rect.Dx()-width))
	y = max(0, min(y, dst.Rect.Dy()-height))
	bg := image.NewUniform(color.RGBA{0, 0, 0, 180})
	draw.Draw(dst, image.Rect(x, y, x+width, y+height), bg, image.Point{}, draw.Over)
	for i, digit := range digits {
		for row, bits := range gridDigits[digit-'0'] {
			for col := 0; col < 5; col++ {
				if bits&(16>>col) == 0 {
					continue
				}
				px, py := x+2+(6*i+col)*scale, y+2+row*scale
				draw.Draw(dst, image.Rect(px, py, px+scale, py+scale), image.White, image.Point{}, draw.Src)
			}
		}
	}
}

func overlayCoordinateGrid(imgBytes []byte, mime string, logicalW, logicalH int) ([]byte, int, error) {
	if logicalW <= 0 || logicalH <= 0 {
		return nil, 0, errors.New("invalid logical dimensions")
	}
	var src image.Image
	var err error
	switch mime {
	case "image/jpeg":
		src, err = jpeg.Decode(bytes.NewReader(imgBytes))
	case "image/png":
		src, err = png.Decode(bytes.NewReader(imgBytes))
	default:
		return nil, 0, errors.New("unsupported grid image format")
	}
	if err != nil {
		return nil, 0, err
	}
	w, h := src.Bounds().Dx(), src.Bounds().Dy()
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(dst, dst.Rect, src, src.Bounds().Min, draw.Src)

	step := 200
	switch short := min(logicalW, logicalH); {
	case short <= 720:
		step = 120
	case short <= 1080:
		step = 150
	}
	project := func(value, pixels, logical int) int {
		return int(math.Round(float64(value) * float64(pixels) / float64(logical)))
	}
	scale := 1
	if min(project(step, w, logicalW), project(step, h, logicalH)) >= 60 {
		scale = 2
	}
	shadow := image.NewUniform(color.RGBA{0, 0, 0, 95})
	line := image.NewUniform(color.NRGBA{0, 230, 160, 140})
	// Project each logical tick independently so rounding never accumulates.
	for x := step; x < logicalW; x += step {
		px := project(x, w, logicalW)
		draw.Draw(dst, image.Rect(px-1, 0, px+2, h), shadow, image.Point{}, draw.Over)
		draw.Draw(dst, image.Rect(px, 0, px+1, h), line, image.Point{}, draw.Over)
	}
	for y := step; y < logicalH; y += step {
		py := project(y, h, logicalH)
		draw.Draw(dst, image.Rect(0, py-1, w, py+2), shadow, image.Point{}, draw.Over)
		draw.Draw(dst, image.Rect(0, py, w, py+1), line, image.Point{}, draw.Over)
	}
	// Paint the labels last so a crossing line cannot obscure the digits.
	for x := step; x < logicalW; x += step {
		drawGridLabel(dst, project(x, w, logicalW)+3, 2, x, scale)
	}
	for y := step; y < logicalH; y += step {
		drawGridLabel(dst, 2, project(y, h, logicalH)+3, y, scale)
	}

	var buf bytes.Buffer
	if mime == "image/jpeg" {
		err = jpeg.Encode(&buf, dst, &jpeg.Options{Quality: 82})
	} else {
		err = png.Encode(&buf, dst)
	}
	if err != nil {
		return nil, 0, err
	}
	return buf.Bytes(), step, nil
}

// Published baselines are immutable. Keep only counts and hashes, not page text
// or actionable IDs from expired snapshots.
type observeBaseline struct {
	GeometryID  string
	TopActivity string
	Filter      string
	Query       string
	Counts      map[[sha256.Size]byte]int
}

func controlSignature(windowID any, node map[string]any) [sha256.Size]byte {
	if windowID == nil {
		windowID = node["window_id"]
	}
	desc, ok := node["content_desc"]
	if !ok {
		desc = node["description"]
	}
	// All values came from a JSON decoder. The array preserves field boundaries
	// even when labels contain separator characters or bounds are objects.
	key, _ := json.Marshal([...]any{
		windowID, node["package"], node["class"], node["resource_id"], node["text"], desc,
		node["bounds"], node["clickable"], node["editable"], node["scrollable"],
		node["enabled"], node["checked"], node["focused"], node["selected"],
	})
	return sha256.Sum256(key)
}

func observeDiff(data map[string]any, in observeArgs, prev *observeBaseline) (*observeBaseline, error) {
	geometryID, _ := data["geometry_id"].(string)
	top, _ := data["visible_top_activity"].(string)
	windows, ok := data["windows"].([]any)
	if !ok || geometryID == "" {
		return nil, errors.New("invalid observation from bridge")
	}
	next := &observeBaseline{
		GeometryID: geometryID, TopActivity: top, Filter: in.Filter, Query: in.Query,
		Counts: make(map[[sha256.Size]byte]int),
	}
	delta := in.Diff && prev != nil && prev.GeometryID == geometryID && prev.TopActivity == top &&
		prev.Filter == in.Filter && prev.Query == in.Query

	changed, unchanged := 0, 0
	kept := windows[:0]
	for _, raw := range windows {
		window, ok := raw.(map[string]any)
		if !ok {
			return nil, errors.New("invalid observation window")
		}
		// Android uses nodes/description. Preserve the spelling supplied by the bridge.
		field := "controls"
		if window[field] == nil {
			field = "nodes"
		}
		nodes, ok := window[field].([]any)
		if !ok && window[field] != nil {
			return nil, errors.New("invalid observation controls")
		}
		changes := nodes[:0]
		for _, entry := range nodes {
			node, ok := entry.(map[string]any)
			if !ok {
				return nil, errors.New("invalid observation control")
			}
			sig := controlSignature(window["window_id"], node)
			next.Counts[sig]++
			if !delta {
				continue
			}
			// Match the nth occurrence only if the previous snapshot had n.
			if next.Counts[sig] <= prev.Counts[sig] {
				unchanged++
				continue
			}
			changes = append(changes, node)
			changed++
		}
		if delta && len(changes) > 0 {
			window[field] = changes
			kept = append(kept, window)
		}
	}
	if !in.Diff {
		return next, nil
	}
	if !delta {
		data["diff_mode"] = "full_baseline"
		return next, nil
	}
	removed := 0
	for sig, count := range prev.Counts {
		removed += max(0, count-next.Counts[sig])
	}
	data["windows"] = kept
	data["diff_mode"] = "delta"
	data["changed_controls"] = changed
	data["unchanged_controls"] = unchanged
	data["removed_controls"] = removed
	data["controls_count"] = changed
	if changed == 0 && removed == 0 {
		data["no_changes"] = true
	}
	return next, nil
}

func enhanceObservation(meta, img []byte, mime string, in observeArgs, prev *observeBaseline) ([]byte, []byte, *observeBaseline, error) {
	if in.Mode == "image" && !in.Grid {
		return meta, img, prev, nil
	}
	var data map[string]any
	decoder := json.NewDecoder(bytes.NewReader(meta))
	decoder.UseNumber() // Preserve large integers in unrelated bridge metadata.
	if err := decoder.Decode(&data); err != nil || data == nil {
		return nil, nil, nil, errors.New("invalid observation from bridge")
	}
	next := prev
	rewrite := false
	if in.Mode != "image" {
		var err error
		next, err = observeDiff(data, in, prev)
		if err != nil {
			return nil, nil, nil, err
		}
		rewrite = in.Diff
	}
	if in.Grid && len(img) > 0 {
		width, _ := data["width"].(json.Number)
		height, _ := data["height"].(json.Number)
		w, _ := strconv.Atoi(width.String())
		h, _ := strconv.Atoi(height.String())
		if w > 0 && h > 0 {
			if out, step, err := overlayCoordinateGrid(img, mime, w, h); err == nil {
				img = out
				data["grid_overlay"], data["grid_step_px"] = true, step
				rewrite = true
			}
		}
	}
	if rewrite {
		var err error
		meta, err = json.Marshal(data)
		if err != nil {
			return nil, nil, nil, err
		}
	}
	return meta, img, next, nil
}
