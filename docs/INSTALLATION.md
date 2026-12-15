# Installation guide

<details>
<summary>🌐 Choose language</summary>

- [English](INSTALLATION.md)
- [فارسی](INSTALLATION.fa.md)
- [العربية](../README_AR.md)
- [Español](../README_ES.md)
- [Bahasa Indonesia](../README_ID.md)
- [日本語](../README_JA.md)
- [Português (Brasil)](../README_PT_BR.md)
- [Русский](../README_RU.md)
- [Türkçe](../README_TR.md)
- [Українська](../README_UK.md)
- [Tiếng Việt](../README_VI.md)
- [简体中文](../README_ZH.md)
- [繁體中文](../README_ZH_TW.md)

</details>

Choose the installation path that matches your server and network access. These instructions are for the **VPN-UI v1.1.0** release. Always download release assets from the [official releases page](https://github.com/ehsankrm/vpn-ui/releases).

## Choose an installation method

| Method | Use it when | Guide |
| --- | --- | --- |
| Online panel install/update | The server can reach GitHub and package repositories. | [Online installation](../README.md#install-or-update-online) |
| Offline/manual panel install | You transfer the binary and installer to a server with limited or no internet. | [Offline installation guide](OFFLINE-INSTALL.md) |
| Node install/update | You are installing a dedicated location agent that connects to a central panel. | [Node guide](NODES.md) |
| PasarGuard migration | You are converting a supported PasarGuard backup to VPN-UI. | [Migration guide](../migration/INSTALL-MIGRATION.fa.md) |

## Manual/offline installation

1. Open the [v1.1.0 release page](https://github.com/ehsankrm/vpn-ui/releases/tag/v1.1.0).
2. Choose the binary for your CPU architecture: \`vpn-ui-amd64\` for Linux x86-64 or \`vpn-ui-arm64\` for Linux ARM64.
3. Download \`install-offline.sh\` and \`SHA256SUMS\` as well.
4. Transfer the files to the server, preferably into the same directory.
5. Verify the downloaded files and run the installer:

\`\`\`bash
sha256sum --ignore-missing -c SHA256SUMS
sudo bash install-offline.sh ./vpn-ui-amd64
# For ARM64, use ./vpn-ui-arm64
\`\`\`

The installer may ask whether to install optional host packages through apt. Answer **No** to keep installation local; answer **Yes** only when apt repositories are reachable. Kernel modules and operating-system packages may still need to be installed separately. Read [all offline installation details](OFFLINE-INSTALL.md) before proceeding.

## Before installing

- Confirm that the server runs Linux amd64 or arm64 and has systemd.
- Back up an existing installation and its database before updating.
- Do not run an installer or binary unless it came from a trusted release and its checksum has been verified.
- A successful panel installation does not prove that every VPN protocol works on that host.

## Related documentation

- [All documentation](INDEX.md)
- [Panel operation guide](PANEL-GUIDE.md)
- [Node installation and management](NODES.md)
- [Offline installation details](OFFLINE-INSTALL.md)
- [Release notes](RELEASE-NOTES-v1.1.0.md)
