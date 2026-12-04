// Copyright 2026 Gin Core Team. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gin

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The body remains readable repeatedly: a multi bind followed by two
// GetRawData calls must all see the same payload (per-request cache).
func TestZZ1112HTTPBodyRepeatedReads(t *testing.T) {
	r := New()
	r.POST("/body", func(c *Context) {
		var req zz1112HTTPReq
		if err := c.ShouldBindMulti(&req); err != nil {
			c.JSON(http.StatusBadRequest, H{"error": err.Error()})
			return
		}
		first, err1 := c.GetRawData()
		second, err2 := c.GetRawData()
		if err1 != nil || err2 != nil {
			c.JSON(http.StatusInternalServerError, H{"error": "raw read failed"})
			return
		}
		c.JSON(http.StatusOK, H{
			"req":       req,
			"firstLen":  len(first),
			"secondLen": len(second),
			"equal":     string(first) == string(second),
		})
	})

	body := `{"name":"repeat","age":22}`
	w := zz1112Serve(t, r, http.MethodPost, "/body", body, MIMEJSON, nil)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	var resp struct {
		Req       zz1112HTTPReq `json:"req"`
		FirstLen  int           `json:"firstLen"`
		SecondLen int           `json:"secondLen"`
		Equal     bool          `json:"equal"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, "repeat", resp.Req.Name)
	assert.Equal(t, 22, resp.Req.Age)
	assert.Equal(t, len(body), resp.FirstLen)
	assert.Equal(t, len(body), resp.SecondLen)
	assert.True(t, resp.Equal)
}
