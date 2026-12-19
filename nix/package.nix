# The sorana daemon and CLI. Pure Go (CGO_ENABLED=0); ONNX Runtime, when a
# local model needs it, is loaded at run time from the path the config names.
{
  lib,
  buildGoModule,
  version,
}:
buildGoModule {
  pname = "sorana";
  inherit version;
  src = lib.fileset.toSource {
    root = ../.;
    fileset = lib.fileset.unions [
      ../go.mod
      ../go.sum
      ../api
      ../audio
      ../cmd
      ../engine
      ../expression
      ../internal
      ../provider
      ../transport
    ];
  };
  # Update with the hash `nix build` reports after go.mod or go.sum change.
  vendorHash = "sha256-rrP66zbx+I8XXLH0NLffpUKC86M75y/S/6dCJwArKj8=";
  # go.mod replaces drkr.io/sorana/api with ./api; the workspace file is for
  # development only.
  env = {
    CGO_ENABLED = "0";
    GOWORK = "off";
  };
  subPackages = ["cmd/sorana"];
  ldflags = [
    "-s"
    "-w"
    "-X main.version=${version}"
  ];
  # scripts/check.sh is the test gate (race tests, replay determinism); the
  # package build only compiles.
  doCheck = false;
  meta = {
    description = "Real-time voice engine for AI agents";
    homepage = "https://github.com/drkr-io/sorana";
    license = lib.licenses.asl20;
    platforms = lib.platforms.unix;
    mainProgram = "sorana";
  };
}
