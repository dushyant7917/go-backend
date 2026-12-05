package service

import (
	"reflect"
	"testing"

	"go-backend/internal/apps/user/models"
	"go-backend/pkg/utils"
)

func TestMergeMetadataValue(t *testing.T) {
	tests := []struct {
		name string
		dst  map[string]interface{}
		src  map[string]interface{}
		want map[string]interface{}
	}{
		{
			name: "flat key overwrite",
			dst:  map[string]interface{}{"profile_picture_key": "old.png", "language_code": "en"},
			src:  map[string]interface{}{"profile_picture_key": "new.png"},
			want: map[string]interface{}{"profile_picture_key": "new.png", "language_code": "en"},
		},
		{
			name: "nested map merge preserves sibling keys",
			dst: map[string]interface{}{
				"status_data": map[string]interface{}{
					"picture_key": "status-pictures/old.png",
					"theme":       "dark",
				},
			},
			src: map[string]interface{}{
				"status_data": map[string]interface{}{
					"picture_key": "status-pictures/new.png",
				},
			},
			want: map[string]interface{}{
				"status_data": map[string]interface{}{
					"picture_key": "status-pictures/new.png",
					"theme":       "dark",
				},
			},
		},
		{
			name: "nested key fully replaced when incoming value isn't a map",
			dst: map[string]interface{}{
				"status_data": map[string]interface{}{
					"picture_key": "status-pictures/old.png",
					"theme":       "dark",
				},
			},
			src:  map[string]interface{}{"status_data": "cleared"},
			want: map[string]interface{}{"status_data": "cleared"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mergeMetadataValue(tt.dst, tt.src)
			if !reflect.DeepEqual(tt.dst, tt.want) {
				t.Errorf("mergeMetadataValue() = %#v, want %#v", tt.dst, tt.want)
			}
		})
	}
}

// app_data is the device's snapshot: an update replaces it, so an advertising ID the app stopped sending is gone, while
// other nested metadata keeps merging.
func TestApplyUserUpdatesReplacesAppData(t *testing.T) {
	user := &models.User{Metadata: utils.Metadata{
		"app_data":    map[string]interface{}{"madid": "old-ad-id", "anon_id": "a1"},
		"status_data": map[string]interface{}{"picture_key": "k", "name": "n"},
	}}
	err := applyUserUpdates(user, models.UpdateUserRequest{Metadata: utils.Metadata{
		"app_data":    map[string]interface{}{"anon_id": "a2"},
		"status_data": map[string]interface{}{"name": "m"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	want := utils.Metadata{
		"app_data":    map[string]interface{}{"anon_id": "a2"},
		"status_data": map[string]interface{}{"picture_key": "k", "name": "m"},
	}
	if !reflect.DeepEqual(user.Metadata, want) {
		t.Fatalf("metadata = %v, want %v", user.Metadata, want)
	}
}
