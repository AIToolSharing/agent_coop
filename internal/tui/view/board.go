package view

import (
	"strconv"
	"strings"

	"github.com/AIToolSharing/agent_coop/internal/model"
)

// RenderBoard gives the board of v: a head line with the revision, the lead and the time, then
// the text. One line of the text is one block, so that a window draws only the lines that it
// shows, and a search finds a line.
func RenderBoard(v *model.Session) Buffer {
	if v.SID == model.AllSessions {
		return Note("open a session to see its board")
	}
	b := v.Board
	if b == nil {
		return Note("no board: coop -l claude starts the lead of a session, and the lead writes the board")
	}
	blocks := []Block{
		{Render: func(o Options) []Line {
			return []Line{Fit(Line{
				Bold("BOARD · rev " + strconv.FormatInt(b.Rev, 10)),
				S(" · lead "), Bold(b.Lead),
				Dim(" · " + Stamp(b.At, o.loc()) + " (" + Age(b.At, o.Now) + " ago)"),
			}, o.Width)}
		}},
		Blank(),
	}
	for line := range strings.SplitSeq(strings.ReplaceAll(b.Text, "\r\n", "\n"), "\n") {
		blocks = append(blocks, Block{Text: strings.ToLower(line), Render: func(o Options) []Line {
			var lines []Line
			for _, part := range Wrap(line, o.Width) {
				lines = append(lines, Fit(Line{S(part)}, o.Width))
			}
			return lines
		}})
	}
	return Buffer{Blocks: blocks}
}
