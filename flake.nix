{
  description = "Sorana: real-time voice engine for AI agents";

  inputs.nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";

  outputs = {
    self,
    nixpkgs,
  }: let
    systems = ["x86_64-linux" "aarch64-linux" "x86_64-darwin" "aarch64-darwin"];
    forAllSystems = f: nixpkgs.lib.genAttrs systems (system: f nixpkgs.legacyPackages.${system});
    version = "0.0.0-${self.shortRev or self.dirtyShortRev or "unknown"}";
  in {
    packages = forAllSystems (pkgs: rec {
      sorana = pkgs.callPackage ./nix/package.nix {inherit version;};
      default = sorana;
    });

    nixosModules.default = {
      lib,
      pkgs,
      ...
    }: {
      imports = [./nix/module.nix];
      services.sorana.package = lib.mkDefault self.packages.${pkgs.stdenv.hostPlatform.system}.sorana;
    };

    formatter = forAllSystems (pkgs: pkgs.alejandra);
  };
}
