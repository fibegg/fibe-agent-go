package pi

import (
	"strings"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/require"
)

func TestRPCFrameBoundaries(t *testing.T) {
	payload := strings.Repeat("x", 8192) + "\u2028\u2029"
	frame := `{"type":"text","value":"` + payload + `"}`
	for _, size := range []int{len(frame) - 1, len(frame)} {
		var observed []string
		p := &PiRPCProcess{turn: &activePiTurn{
			onEvent: func(m map[string]any) { observed = append(observed, m["value"].(string)) },
			onFail:  func(error) {},
		}}
		stream := "\n" + frame + "\n" + `{"type":"text","value":"tail"}` + "\n" + frame[:12]
		p.readRecords(iotest.HalfReader(strings.NewReader(stream)), size)
		if size < len(frame) {
			require.ErrorContains(t, p.failErr, "too large")
			require.Empty(t, observed)
		} else {
			require.NoError(t, p.failErr)
			require.Equal(t, []string{payload, "tail"}, observed)
		}
	}
}
