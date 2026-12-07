{suitePackages}: {
  # keep-sorted start
  config,
  lib,
  # keep-sorted end
  ...
}: let
  inherit
    (lib)
    # keep-sorted start
    mkDefault
    mkEnableOption
    mkOption
    types
    # keep-sorted end
    ;

  cfg = config.programs.albedo;
  validEnvironment = environment:
    lib.all (name: builtins.match "[A-Za-z_][A-Za-z0-9_]*" name != null)
    (builtins.attrNames environment);
in {
  imports = [
    # keep-sorted start
    (import ../src/server/nix/home-manager/module.nix {albedoPackage = suitePackages.albedo-patched;})
    (import ./home-manager/runtime.nix {inherit suitePackages;})
    ./home-manager/formatter.nix
    ./home-manager/icons.nix
    ./home-manager/linter.nix
    ./home-manager/lsp.nix
    ./home-manager/mcp.nix
    # keep-sorted end
  ];

  options.programs.albedo = {
    showDiffs = mkEnableOption "diff display by default";
    environment = mkOption {
      type = types.attrsOf types.str;
      default = {};
      description = "Public CLI environment. Values are stored in Nix; do not put credentials here.";
    };
    appendInstructions = mkOption {
      type = types.nullOr types.path;
      default = null;
      description = "Public instruction file appended through ~/.agents/APPEND_SYSTEM.md.";
    };
  };

  config = {
    # Keep the suite's runtime directory; upstream's default is ~/.albedo.
    services.albedo.home = mkDefault "${config.xdg.dataHome}/albedo";
    assertions = [
      {
        assertion = validEnvironment cfg.environment && !(cfg.environment ? ALBEDO_HOME);
        message = "Albedo environment names must be valid; set services.albedo.home instead of ALBEDO_HOME.";
      }
      {
        assertion = lib.hasPrefix "/" config.services.albedo.home;
        message = "services.albedo.home must be an absolute path.";
      }
    ];
  };
}
