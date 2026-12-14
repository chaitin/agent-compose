package echofn

import (
	"encoding/json"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestEpochTimeAPI_EncodesNestedBsonDDateTimeAsFloat(t *testing.T) {
	testEpochTimeAPIEncodesNestedBsonDDateTimeAsFloat(t)
}

func testEpochTimeAPIEncodesNestedBsonDDateTimeAsFloat(t *testing.T) {
	t.Helper()
	api := newEpochTimeAPI()

	dt := bson.NewDateTimeFromTime(time.Unix(0, 0).UTC().Add(1234 * time.Millisecond))

	payload := bson.M{
		"outer": bson.D{{Key: "create_time", Value: dt}},
	}

	b, err := api.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	var got struct {
		Outer struct {
			CreateTime float64 `json:"create_time"`
		} `json:"outer"`
	}
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatalf("decode marshaled datetime: %v", err)
	}
	if got.Outer.CreateTime != 1.234 {
		t.Fatalf("nested datetime = %v, want 1.234; JSON: %s", got.Outer.CreateTime, b)
	}
}
