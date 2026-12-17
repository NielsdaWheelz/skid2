# standalone swift 6.4 linker warnings

on the standalone command line tools, relinking during `scripts/check` makes `ld` warn about two missing search paths. swiftpm passes `Developer/Library/Frameworks` and `Developer/usr/lib` under the toolchain root. this installation puts the testing frameworks and library under `Library/Developer/{Frameworks,usr/lib}`.

the app links and both swift suites pass. the build log still contains warnings. close when a fresh app and test link succeeds without either warning or diagnostic suppression. remove the narrow linker exception in `TestLiveSwiftE2E` then.

turn pr c verification used a temporary `DEVELOPER_DIR` ending in `CommandLineTools`. it linked `usr`, `Library` and `SDKs` to the installed directories and provided `Developer/usr -> ../usr` and `Developer/Library -> ../Library`. this resolved both search paths without suppressing diagnostics. the default installation is unchanged.
