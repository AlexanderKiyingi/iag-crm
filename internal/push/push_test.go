package push

import (
	"encoding/base64"
	"strings"
	"testing"
)

func TestCheckSubscriptionTakesOnlyBrowserPushServices(t *testing.T) {
	key := base64.RawURLEncoding.EncodeToString(make([]byte, 65))
	auth := base64.RawURLEncoding.EncodeToString(make([]byte, 16))
	for _, ok := range []string{
		"https://fcm.googleapis.com/fcm/send/abc", "https://updates.push.services.mozilla.com/wpush/v2/x",
		"https://web.push.apple.com/abc", "https://wns2-par02p.notify.windows.com/w/?token=x",
	} {
		if err := CheckSubscription(ok, key, auth); err != nil {
			t.Errorf("%s refused: %v", ok, err)
		}
	}
	for _, bad := range []string{
		"", "http://fcm.googleapis.com/x", "https://iag-finance.railway.internal:3006/v1/x", "https://169.254.169.254/",
		"https://fcm.googleapis.com.evil.test/x", "https://evilfcm.googleapis.com/x", "https://fcm.googleapis.com:8080/x",
		"https://fcm.googleapis.com@evil.test/x", "https://push.apple.com.evil.test/", "https://web.push.apple.com/" + strings.Repeat("a", 2100),
	} {
		if err := CheckSubscription(bad, key, auth); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
	if CheckSubscription("https://fcm.googleapis.com/x", "AAAA", auth) == nil || CheckSubscription("https://fcm.googleapis.com/x", key, "!!") == nil {
		t.Error("bad keys were accepted")
	}
}
