package sdk

import (
	"encoding/json"
	"testing"
)

func TestSignInDataUnmarshalPointsAliases(t *testing.T) {
	tests := []struct {
		name string
		body string
		want int
	}{
		{
			name: "actual points_num string field",
			body: `{"continuous_day":1,"points_num":"1","is_footprint":0,"received_extra_rewards":0,"first_require_sign":1}`,
			want: 1,
		},
		{
			name: "actual points_num number field",
			body: `{"continuous_day":1,"points_num":3,"is_footprint":0,"received_extra_rewards":0,"first_require_sign":1}`,
			want: 3,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var data SignInData
			if err := json.Unmarshal([]byte(tt.body), &data); err != nil {
				t.Fatalf("unmarshal sign in data: %v", err)
			}
			if got := int(data.Points); got != tt.want {
				t.Fatalf("points = %d, want %d", got, tt.want)
			}
		})
	}
}
