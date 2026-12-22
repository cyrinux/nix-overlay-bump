{
  description = "Nix overlay bump helper";

  inputs.nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";

  outputs = { self, nixpkgs }:
    let
      systems = [ "x86_64-linux" "aarch64-linux" "aarch64-darwin" "x86_64-darwin" ];
      forAllSystems = f: nixpkgs.lib.genAttrs systems (system: f nixpkgs.legacyPackages.${system});

      # The package, as a function of a nixpkgs set, so it also works as an overlay.
      nixOverlayBumpFor = pkgs:
        let
          inherit (pkgs) lib;
          version = "0.0.3";
        in
        pkgs.buildGoModule {
          pname = "nix-overlay-bump";
          inherit version;

          # Only the Go sources; a README edit does not rebuild.
          src = lib.fileset.toSource {
            root = ./.;
            fileset = lib.fileset.unions [
              ./go.mod
              ./go.sum
              ./main.go
            ];
          };
          vendorHash = null;

          meta = {
            description = "Nix overlay bump helper";
            homepage = "https://github.com/cyrinux/nix-overlay-bump";
            license = lib.licenses.gpl2;
            mainProgram = "nix-overlay-bump";
          };
        };
    in
    {
      packages = forAllSystems (pkgs: rec {
        nix-overlay-bump = nixOverlayBumpFor pkgs;
        default = nix-overlay-bump;
      });

      apps = forAllSystems (pkgs: {
        default = {
          type = "app";
          program = "${nixOverlayBumpFor pkgs}/bin/nix-overlay-bump";
          meta.description = "Nix overlay bump helper";
        };
      });

      overlays.default = final: _prev: { nix-overlay-bump = nixOverlayBumpFor final; };

      devShells = forAllSystems (pkgs: {
        default = pkgs.mkShell {
          inputsFrom = [ (nixOverlayBumpFor pkgs) ];
          packages = [ pkgs.go ];
        };
      });

      formatter = forAllSystems (pkgs: pkgs.nixpkgs-fmt);
    };
}
