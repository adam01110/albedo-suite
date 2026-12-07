{suitePackages}: {
  # keep-sorted start
  config,
  lib,
  pkgs,
  # keep-sorted end
  ...
}: let
  inherit
    (lib)
    # keep-sorted start
    escapeShellArg
    escapeShellArgs
    mapAttrs
    mapAttrsToList
    mkDefault
    mkIf
    recursiveUpdate
    # keep-sorted end
    ;
  inherit
    (pkgs)
    # keep-sorted start
    makeWrapper
    symlinkJoin
    # keep-sorted end
    ;

  jsonFormat = pkgs.formats.json {};

  cfg = config.programs.albedo;
  service = config.services.albedo;
  manages = cfg.enable || service.enable;
  providers = service.settings.config or {};

  mkServer = name: server: let
    launchConfig = jsonFormat.generate "albedo-${name}-mcp.json" {
      inherit (server) args command environment;
      runtimePath = lib.makeBinPath server.runtimeInputs;
      secrets = server.secretFiles;
    };
  in
    recursiveUpdate server.extraSettings ({
        inherit (server) description;
        args = ["${launchConfig}"];
        command = lib.getExe suitePackages.albedo-mcp-launcher;
        type = "stdio";
      }
      // lib.optionalAttrs (server.idleTimeoutMs != null) {
        inherit (server) idleTimeoutMs;
      });

  # The component commands can start on their own, so each gets the runtime.
  wrapped = symlinkJoin {
    name = "albedo-wrapped";
    meta.mainProgram = "albedo";
    paths = [
      (
        if cfg.showDiffs
        then suitePackages.albedo-defaults
        else suitePackages.albedo-patched
      )
    ];
    nativeBuildInputs = [makeWrapper];
    postBuild = ''
      for name in albedo albedo-{acp,server,tui,web}; do
        [[ -e $out/bin/$name ]] || continue
        wrapProgram $out/bin/$name \
          --set ALBEDO_HOME ${escapeShellArg service.home} \
          ${escapeShellArgs (lib.concatLists (mapAttrsToList (name: value: ["--set" name value]) cfg.environment))}
      done
    '';
  };
in {
  config = {
    programs.albedo.package = mkDefault wrapped;

    # Suite extensions write their sections of extensions.json.
    services.albedo.settings.extensions = {
      enabled = {
        formatter = service.formatter.enable;
        linter = service.linter.enable;
        lsp = service.lsp.enable;
        mcp = service.mcp.enable;
      };
      formatter = service.formatter.settings;
      linter = service.linter.settings;
      lsp = service.lsp.settings;
      mcp = {
        inherit (service.mcp) idleTimeoutMs lazy;
        servers = mapAttrs mkServer service.mcp.servers;
      };
    };

    assertions = [
      {
        assertion = !(providers ? active) || (providers.providers or {}) ? ${providers.active or ""};
        message = "services.albedo.settings.config.active must name a profile in config.providers.";
      }
    ];

    home = {
      sessionVariables = mkIf cfg.enable {ALBEDO_HOME = service.home;};
      file = mkIf (cfg.enable && cfg.appendInstructions != null) {
        ".agents/APPEND_SYSTEM.md".source = cfg.appendInstructions;
      };
      # Upstream merges settings without checking for a running daemon.
      activation.checkAlbedoDaemon = mkIf manages (lib.hm.dag.entryBefore ["writeBoundary"] ''
        run ${lib.getExe suitePackages.albedo-settings-guard} ${escapeShellArg service.home}
      '');
    };
  };
}
