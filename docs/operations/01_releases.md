# Releases

Releases are cut by pushing a `vX.Y.Z` tag on `main`. [`.github/workflows/release.yml`](../../.github/workflows/release.yml) runs [GoReleaser](https://goreleaser.com) with [`.goreleaser.yaml`](../../.goreleaser.yaml), which builds Linux, macOS, and Windows binaries for `amd64` and `arm64`, stamps the tag version into [`internal/buildinfo`](../../internal/buildinfo/buildinfo.go), and publishes the archives with a `checksums.txt` to a GitHub release.

## Asset names are a contract

SSH environments download `xocode_<os>_<arch>.tar.gz` and `checksums.txt` from `releases/download/v<client-version>` on the remote host (see [`internal/ssh/bootstrap.go`](../../internal/ssh/bootstrap.go)). Renaming the archives, changing their format, or dropping the checksum file breaks `xocode environment link --ssh` for everyone on that release. Change the bootstrap script and the GoReleaser templates together.

## Cut a release

1. Make sure CI is green on the `main` commit you want to ship.
2. Dry-run the build locally with `goreleaser release --snapshot --clean --skip=publish` and check `dist/` for six archives plus `checksums.txt`.
3. Tag and push:

   ```bash
   git tag -a v0.2.0 -m v0.2.0
   git push origin v0.2.0
   ```

4. Watch the Release workflow with `gh run watch`, then edit the generated notes on the GitHub release page to lead with what users get.
5. Confirm the published release lists every archive and that `xocode version` from a downloaded archive prints the tag version.

Delete a failed draft release and its tag before retrying the same version.
