{inputs, ...}: {
  imports = [inputs.treefmt-nix.flakeModule];

  perSystem = {
    # keep-sorted start
    pkgs,
    upstreamPkgs,
    # keep-sorted end
    ...
  }: let
    tomlFormat = pkgs.formats.toml {};

    # Upstream's ruff rules. Relative paths in a --config file resolve from
    # the tree root, so its test/** ignores cover the suite's test/.
    ruffOptions = [
      "--no-cache"
      "--config"
      "${tomlFormat.generate "ruff.toml" {extend = "${inputs.albedo}/pyproject.toml";}}"
    ];
  in {
    treefmt = {
      settings = {
        global.excludes = [
          # keep-sorted start
          ".tack/default.nix"
          ".tack/pins.lock.json"
          "src/**"
          # keep-sorted end
        ];
        formatter = {
          ruff-check.options = ruffOptions;
          ruff-format.options = ruffOptions;
        };
      };

      # Upstream's Python and Gleam toolchains, as upstream's treefmt uses.
      programs = {
        # keep-sorted start block=yes
        alejandra.enable = true;
        deadnix.enable = true;
        gleam = {
          enable = true;
          package = upstreamPkgs.gleam;
        };
        keep-sorted.enable = true;
        nixf-diagnose.enable = true;
        ruff-check = {
          enable = true;
          package = upstreamPkgs.ruff;
        };
        ruff-format = {
          enable = true;
          package = upstreamPkgs.ruff;
        };
        statix.enable = true;
        # keep-sorted end
      };
    };
  };
}
