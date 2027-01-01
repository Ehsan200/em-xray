package xray

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestBindOutbound(t *testing.T) {
	ob := `{"protocol":"vless","streamSettings":{"network":"xhttp","sockopt":{"mark":7},"xhttpSettings":{"extra":{"downloadSettings":{"address":"b.example.com"}}}}}`
	got, err := BindOutbound(ob, Egress{Up: true, Iface: "ppp1", Source: "10.9.0.2"})
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		SendThrough    string
		StreamSettings struct {
			Sockopt struct {
				Mark      int
				Interface string
			}
			XhttpSettings struct {
				Extra struct {
					DownloadSettings struct{ Sockopt struct{ Interface string } }
				}
			}
		}
	}
	if err := json.Unmarshal([]byte(got), &v); err != nil {
		t.Fatal(err)
	}
	st := v.StreamSettings
	if v.SendThrough != "10.9.0.2" || st.Sockopt.Interface != "ppp1" || st.Sockopt.Mark != 7 {
		t.Errorf("bound to %+v", v)
	}
	if st.XhttpSettings.Extra.DownloadSettings.Sockopt.Interface != "ppp1" {
		t.Error("the separate download connection would leave by the default route")
	}
	if got, err := BindOutbound(ob, Egress{Iface: "ppp1"}); err != nil || !strings.Contains(got, "blackhole") {
		t.Errorf("down: %s, %v", got, err)
	}
}

func TestCanonicalVia(t *testing.T) {
	for in, want := range map[string]string{"": "", "none": "", "direct": "", "vpn:office": "vpn:office", "iface:ppp0": "iface:ppp0", "xray:a": "!", "office": "!"} {
		got, err := CanonicalVia(in)
		if err != nil {
			got = "!"
		}
		if got != want {
			t.Errorf("%q: %q (%v), want %q", in, got, err, want)
		}
	}
	if CheckVia(`{"protocol":"hysteria"}`) == nil {
		t.Error("hysteria accepted, though it would leave by the default route")
	}
}
