{inputs, ...}: {
  perSystem = {
    # keep-sorted start
    pkgs,
    system,
    # keep-sorted end
    ...
  }: let
    inherit (pkgs) mkShell;

    upstreamPkgs = inputs.albedo.inputs.nixpkgs.legacyPackages.${system};
    beam = upstreamPkgs.beam.packages.erlang_29;
  in {
    devShells = {
      default = mkShell {
        shellHook = ''
          mkdir -p .direnv
          ln -sfn ${inputs.albedo} .direnv/albedo-upstream
        '';
      };

      # The toolchains of upstream's builds, for scripts/overlay-tree.sh.
      overlay-tree = upstreamPkgs.mkShell {
        packages = [
          # keep-sorted start
          (beam.rebar3WithPlugins {plugins = [beam.pc];})
          beam.erlang
          upstreamPkgs.gleam
          upstreamPkgs.go_1_27
          upstreamPkgs.python315
          # keep-sorted end
        ];
      };
    };
  };
}
