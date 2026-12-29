{inputs, ...}: {
  perSystem = {
    # keep-sorted start
    pkgs,
    system,
    upstreamPkgs,
    # keep-sorted end
    ...
  }: let
    inherit (pkgs) mkShell;
    inherit (pkgs.lib) getExe;
    inherit (inputs.albedo.packages.${system}) albedo-apigen gleam-openapi;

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
        # Upstream's codegen.sh fetches Go modules unless it finds this.
        ALBEDO_APIGEN_BIN = getExe albedo-apigen;
        packages = [
          # keep-sorted start
          (beam.rebar3WithPlugins {plugins = [beam.pc];})
          beam.erlang
          gleam-openapi
          upstreamPkgs.gleam
          upstreamPkgs.go_1_27
          upstreamPkgs.python315
          # keep-sorted end
        ];
      };
    };
  };
}
