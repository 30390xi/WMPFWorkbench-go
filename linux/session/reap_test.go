//go:build unix

package session

import "testing"

func TestCarriesMarker(t *testing.T) {
	wanted := []string{"--wmpf_root_dir=/lab/run/root", "--database=/lab/run/root/crashinfo", "--database=/lab/run/root/web/crash"}
	cmdlines := map[string][]byte{
		// The runtime rewrites its command line into one string.
		"one string": []byte("/opt/wechat/RadiumWMPF/runtime/WeChatAppEx --log-level=2 --wmpf_root_dir=/lab/run/root --enable-applet-v3\x00"),
		// Its crash handler keeps the arguments apart.
		"separate arguments": []byte("/opt/wechat/RadiumWMPF/runtime/crashpad_handler\x00--database=/lab/run/root/web/crash\x00--annotation=product=WeChatAppEx\x00"),
		// The marker is the last argument.
		"last argument": []byte("helper\x00--wmpf_root_dir=/lab/run/root\x00"),
		// The host keeps the crash database under the root.
		"crash database under the root": []byte("crashpad_handler\x00--database=/lab/run/root/crashinfo\x00"),
	}
	for name, cmdline := range cmdlines {
		if !carriesMarker(cmdline, wanted) {
			t.Errorf("%s: the marker was not found", name)
		}
	}
	for name, cmdline := range map[string][]byte{
		"a longer path": []byte("WeChatAppEx\x00--wmpf_root_dir=/lab/run/root/web\x00"),
		"a prefix":      []byte("WeChatAppEx\x00--wmpf_root_dir=/lab/run/root2\x00"),
		"another root":  []byte("WeChatAppEx --wmpf_root_dir=/lab/other/root\x00"),
	} {
		if carriesMarker(cmdline, wanted) {
			t.Errorf("%s: matched", name)
		}
	}
}
