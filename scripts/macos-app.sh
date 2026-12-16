#!/bin/sh
set -eu
cd "$(dirname "$0")/.."
signing_hash() {
    security find-identity -v -p codesigning |
        awk '$3 == "\"SkidDev\"" && length($2) == 40 && $2 ~ /^[[:xdigit:]]+$/ { print $2; exit }'
}
case "$#:${1-}" in
    0:) config=release ;;
    1:--debug) config=debug ;;
    1:--setup-cert)
        identities=$(security find-identity -p codesigning)
        if echo "$identities" | grep -q '"SkidDev"'; then
            if [ -n "$(signing_hash)" ]; then
                echo "SkidDev certificate already installed"
                exit 0
            fi
            echo "SkidDev already exists but is invalid for signing. Check its expiry and Code Signing trust in Keychain Access." >&2
            exit 1
        fi
        dir=$(mktemp -d)
        trap 'rm -rf "$dir"' EXIT INT TERM
        cat > "$dir/cert.conf" <<'CONF'
[req]
distinguished_name = dn
[dn]
[signing]
basicConstraints = critical,CA:FALSE
keyUsage = critical,digitalSignature
extendedKeyUsage = critical,codeSigning
CONF
        /usr/bin/openssl req -x509 -newkey rsa:2048 -nodes -sha256 -days 3650 -subj /CN=SkidDev \
            -config "$dir/cert.conf" -extensions signing -keyout "$dir/key.pem" -out "$dir/cert.pem"
        /usr/bin/openssl pkcs12 -export -inkey "$dir/key.pem" -in "$dir/cert.pem" -name SkidDev \
            -keypbe PBE-SHA1-3DES -certpbe PBE-SHA1-3DES -macalg sha1 -out "$dir/identity.p12" -passout pass:skid
        keychain="$HOME/Library/Keychains/login.keychain-db"
        security import "$dir/identity.p12" -f pkcs12 -k "$keychain" -P skid -T /usr/bin/codesign
        security add-trusted-cert -p codeSign -k "$keychain" "$dir/cert.pem"
        echo "installed SkidDev signing certificate"
        exit 0 ;;
    *) echo "usage: $0 [--debug | --setup-cert]" >&2; exit 2 ;;
esac

swift build --package-path macos -c "$config" --product SkidApp --only-use-versions-from-resolved-file
bin_dir=$(swift build --package-path macos -c "$config" --show-bin-path --only-use-versions-from-resolved-file)
app=macos/.build/Skid.app
rm -rf "$app"
mkdir -p "$app/Contents/MacOS" "$app/Contents/Resources"
cp "$bin_dir/SkidApp" "$app/Contents/MacOS/SkidApp"
cp -R macos/Sources/SkidApp/Fonts "$app/Contents/Resources/Fonts"
cat > "$app/Contents/Info.plist" <<'PLIST'
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>ATSApplicationFontsPath</key><string>Fonts</string>
    <key>CFBundleIdentifier</key><string>com.skid2.app</string>
    <key>CFBundleName</key><string>Skid</string>
    <key>CFBundleExecutable</key><string>SkidApp</string>
    <key>CFBundlePackageType</key><string>APPL</string>
    <key>CFBundleShortVersionString</key><string>0.1</string>
    <key>CFBundleVersion</key><string>1</string>
    <key>LSMinimumSystemVersion</key><string>15.0</string>
    <key>NSHighResolutionCapable</key><true/>
    <key>NSAppTransportSecurity</key><dict><key>NSAllowsLocalNetworking</key><true/></dict>
</dict>
</plist>
PLIST
identity=$(signing_hash)
if [ -z "$identity" ]; then
    identity=-
    echo "note: ad-hoc signed; run scripts/macos-app.sh --setup-cert once so macOS notification permissions persist across rebuilds" >&2
fi
codesign --force --sign "$identity" "$app"
