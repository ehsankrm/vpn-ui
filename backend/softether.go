package backend

import "os"

// SoftEtherBundleRoot is where the embedded SoftEther 5.2.5192 bundle unpacks.
// It matches softetherInstallDir in web/service/softether.go.
const (
	SoftEtherBundleRoot = "/usr/local/vpnserver"
	SoftEtherServerBin  = SoftEtherBundleRoot + "/vpnserver"
	SoftEtherCmdBin     = SoftEtherBundleRoot + "/vpncmd"
)

func softetherBundleName() string { return archDir() + "/softether-bundle.tgz" }

// HasSoftEtherBundle reports whether a prebuilt SoftEther 5.2.5192 bundle is
// embedded for this architecture.
func HasSoftEtherBundle() bool {
	f, err := bundleFS.Open(softetherBundleName())
	if err != nil {
		return false
	}
	_ = f.Close()
	return true
}

// SoftEtherBundleReady reports whether the SoftEther bundle is embedded AND
// vpnserver + vpncmd are already extracted on disk.
func SoftEtherBundleReady() bool {
	if !HasSoftEtherBundle() {
		return false
	}
	for _, p := range []string{SoftEtherServerBin, SoftEtherCmdBin} {
		st, err := os.Stat(p)
		if err != nil || st.IsDir() {
			return false
		}
	}
	return true
}

// ExtractSoftEtherBundle untars the embedded SoftEther 5.2.5192 bundle to the
// filesystem root (its entries are rooted at usr/local/vpnserver). It does not
// include vpn_server.config so existing hubs and accounts remain untouched.
func ExtractSoftEtherBundle() error {
	if !HasSoftEtherBundle() {
		return nil
	}
	return extractBundleTGZ(softetherBundleName())
}
