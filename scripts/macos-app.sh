#!/bin/sh
set -eu
cd "$(dirname "$0")/.."
case "$#:${1-}" in
    0:) config=release ;;
    1:--debug) config=debug ;;
    *) echo "usage: $0 [--debug]" >&2; exit 2 ;;
esac

swift build --package-path macos -c "$config" --product SkidApp --only-use-versions-from-resolved-file
bin_dir=$(swift build --package-path macos -c "$config" --show-bin-path --only-use-versions-from-resolved-file)
app=macos/.build/Skid.app
rm -rf "$app"
mkdir -p "$app/Contents/MacOS"
cp "$bin_dir/SkidApp" "$app/Contents/MacOS/SkidApp"
cat > "$app/Contents/Info.plist" <<'PLIST'
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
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
identity=-
if security find-identity -v -p codesigning | grep -q '"SkidDev"'; then identity=SkidDev; fi
codesign --force --sign "$identity" "$app"
