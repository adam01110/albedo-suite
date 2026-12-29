{albedoPackages}: {
  config,
  lib,
  pkgs,
  ...
}: let
  inherit (service) web;
  webArgs =
    [
      (serviceProgram web.package "albedo-web")
      "--foreground"
      "--service"
      "--no-open"
      "--bind-url=${
        if web.bindURL == null
        then ""
        else web.bindURL
      }"
    ]
    ++ lib.optional (web.noAuth != null) "--no-auth=${lib.boolToString web.noAuth}"
    ++ ["--port" (toString web.port)]
    ++ lib.optionals (web.allowedNetworks != null) (
      if web.allowedNetworks == []
      then ["--local"]
      else lib.concatMap (network: ["--allow" network]) web.allowedNetworks
    )
    ++ lib.optional web.tailnetHttps "--tailnet-https";
  tailnetBind = builtins.match "http://(localhost|127[.]0[.]0[.]1|0[.]0[.]0[.]0)(:([0-9]+))?/?" (lib.toLower (
    if web.bindURL == null
    then "http://localhost"
    else web.bindURL
  ));
  tailnetPort =
    if tailnetBind == null
    then null
    else builtins.elemAt tailnetBind 2;
  client = config.programs.albedo;
  service = config.services.albedo;
  # albedo-suite: the client alone also manages the home and its settings.
  manages = client.enable || service.enable;
  jsonFormat = pkgs.formats.json {};
  allowedDocuments = ["config" "extensions" "capabilities" "picker"];
  unsupportedDocuments = lib.filter (name: !(lib.elem name allowedDocuments)) (lib.attrNames service.settings);

  declaredExtensions = service.settings.extensions or {};
  declaredMcpServers = declaredExtensions.mcp.servers or {};
  # A server declared in services.albedo.settings replaces the imported one
  # of the same name as a whole, so only the shared servers without one are read.
  survivingRawServers = removeAttrs config.programs.mcp.servers (lib.attrNames declaredMcpServers);

  # programs.mcp.servers in Albedo's native MCP server shape. home-manager's helpers set
  # `type` and wrap file-backed env entries in a script that reads them when
  # the server starts. Albedo has no templating, so a value becomes a native
  # reference only where the whole value is one: "{env:VAR}" everywhere, and
  # "Bearer {env:VAR}" in an Authorization header, which becomes the server's
  # `bearerTokenEnvVar` and stops being a header.
  importsMcpServers = manages && service.enableMcpIntegration && config.programs.mcp.enable;
  envPattern = "[{]env:([A-Za-z_][A-Za-z0-9_]*)[}]";
  bearerPattern = "[Bb]earer [{]env:([A-Za-z_][A-Za-z0-9_]*)[}]";
  capture = pattern: value:
    if lib.isString value
    then builtins.match pattern value
    else null;
  toNativeValue = value: let
    placeholder = capture envPattern value;
  in
    if placeholder == null
    then value
    else {env = lib.head placeholder;};
  # The variable an Authorization header sends as its bearer token. Albedo has
  # no header templating, but it sends a named variable as the bearer token, so
  # this one header can keep its meaning instead of being refused.
  bearerHeader = headers: let
    named = lib.filter (name:
      lib.toLower name == "authorization" && capture bearerPattern headers.${name} != null)
    (lib.attrNames headers);
  in
    if named == []
    then null
    else {
      name = lib.head named;
      variable = lib.head (capture bearerPattern headers.${lib.head named});
    };
  importMcpServer = name: server: let
    transformed = lib.hm.mcp.transformMcpServer {
      inherit server;
      extraTransforms = [
        lib.hm.mcp.addType
        (lib.hm.mcp.wrapEnvFilesCommand {inherit pkgs name;})
      ];
    };
    valueMaps = lib.filterAttrs (field: _: field == "env" || field == "headers") transformed;
    translated = transformed // lib.mapAttrs (_: lib.mapAttrs (_: toNativeValue)) valueMaps;
    headers = translated.headers or {};
    bearer = bearerHeader headers;
  in
    if bearer == null
    then translated
    else let
      remaining = removeAttrs headers [bearer.name];
    in
      (removeAttrs translated ["headers"])
      // {bearerTokenEnvVar = bearer.variable;}
      // lib.optionalAttrs (remaining != {}) {headers = remaining;};
  importedMcpServers = lib.optionalAttrs importsMcpServers (lib.mapAttrs importMcpServer survivingRawServers);
  # Every import that reaches the declaration, after translation.
  survivingMcpImports = importedMcpServers;
  # Importing into an extension that is off would do nothing, so a non-empty
  # import turns `mcp` on unless the declaration says otherwise.
  extensionsWithMcpImports =
    declaredExtensions
    // {
      enabled = {mcp = true;} // declaredExtensions.enabled or {};
      mcp = declaredExtensions.mcp or {} // {servers = importedMcpServers // declaredMcpServers;};
    };
  effectiveSettings =
    if importedMcpServers == {}
    then service.settings
    else service.settings // {extensions = extensionsWithMcpImports;};

  # Albedo fails the whole `mcp` section for a bad name or type, and would send
  # any other "{env:...}" or "{file:...}" text as a literal credential.
  validMcpServerName = name: builtins.match "[A-Za-z0-9][A-Za-z0-9_-]{0,63}" name != null;
  unresolvedPlaceholders = server:
    lib.concatMap (field:
      lib.mapAttrsToList (key: _: "${field}.${key}") (lib.filterAttrs (_: value:
        lib.isString value && (lib.hasInfix "{env:" value || lib.hasInfix "{file:" value))
      server.${field} or {}))
    ["env" "headers"];
  # One token has one variable: the header a client sends and the field Albedo
  # reads cannot name two. Servers the import never reads go unchecked, as they
  # do for every other problem.
  mcpBearerConflicts = lib.optionals importsMcpServers (lib.concatLists (lib.mapAttrsToList (name: server: let
    bearer = bearerHeader (server.headers or {});
    declared = server.bearerTokenEnvVar or null;
  in
    lib.optional (bearer != null && declared != null && declared != bearer.variable)
    "programs.mcp.servers.${name}: headers.${bearer.name} sends ${bearer.variable}, but bearerTokenEnvVar names ${declared}. Name one variable.")
  survivingRawServers));
  mcpImportProblems =
    lib.concatLists (lib.mapAttrsToList (name: server:
      lib.optional (!validMcpServerName name)
      "programs.mcp.servers.${name}: Albedo server names start with a letter or digit, use only letters, digits, '_' and '-', and have at most 64 characters."
      ++ lib.optional (!lib.elem (server.type or null) ["stdio" "http"])
      "programs.mcp.servers.${name}: Albedo supports only type \"stdio\" or \"http\", not ${builtins.toJSON (server.type or null)}."
      ++ map (path: "programs.mcp.servers.${name}.${path}: Albedo would send this placeholder as text. Use a whole \"{env:NAME}\" value, or \"Bearer {env:NAME}\" as an Authorization header, with a valid variable name.")
      (unresolvedPlaceholders server))
    survivingMcpImports)
    ++ mcpBearerConflicts;

  documents = lib.filterAttrs (_: value: value != {}) effectiveSettings;
  staticSettings = lib.mapAttrs (name: value: jsonFormat.generate "albedo-${name}.json" value) documents;
  settingsMergeScript = lib.concatStrings (lib.mapAttrsToList (name: file:
    lib.hm.generators.mkImpureConfigMerger {
      inherit pkgs;
      staticSettings = file;
      format = "json";
      empty = "{}";
      jqOperation = "$dynamic * $static";
      path = "${albedoHome}/${name}.json";
      mode = "600";
    })
  staticSettings);
  albedoHome = service.home;
  # copyApps installs a real bundle at a stable path in the configured directory.
  appsDirectory =
    lib.optionalString config.targets.darwin.copyApps.enable config.targets.darwin.copyApps.directory;
  bundleFromAppsDirectory =
    pkgs.stdenv.hostPlatform.isDarwin
    && service.enable
    && service.appBundle != null
    && service.installAppBundle
    && appsDirectory != "";
  bundleProgram =
    if bundleFromAppsDirectory
    then "${config.home.homeDirectory}/${appsDirectory}/Albedo.app/Contents/MacOS/albedo"
    else "${service.appBundle}/Applications/Albedo.app/Contents/MacOS/albedo";
  # Environment= replaces the manager's PATH and cannot expand $PATH. Keep
  # its ordering (notably NixOS's setuid wrappers) and fill in missing tools
  # even when the service starts before a login shell has imported its PATH.
  inheritPath = pkgs.stdenv.hostPlatform.isLinux && !(config.systemd.user.sessionVariables ? PATH);
  profileBins =
    [config.home.profileDirectory]
    ++ lib.optional (config.nix.package != null) config.nix.package;
  systemPath = "/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin";
  fallbackPath = lib.makeBinPath (profileBins ++ ["/nix/var/nix/profiles/default" "/run/wrappers" "/run/current-system/sw"]) + ":" + systemPath;
  serviceProgram = package: name: let
    program = lib.getExe' package name;
    launcher = pkgs.runCommand "${name}-service" {nativeBuildInputs = [pkgs.makeWrapper];} ''
      makeWrapper ${lib.escapeShellArg program} "$out/bin/${name}" \
        --suffix PATH : ${lib.escapeShellArg fallbackPath}
    '';
  in
    if inheritPath
    then "${launcher}/bin/${name}"
    else program;
  environment =
    {ALBEDO_HOME = albedoHome;}
    // lib.optionalAttrs (!inheritPath) {
      PATH =
        if pkgs.stdenv.hostPlatform.isLinux
        then config.systemd.user.sessionVariables.PATH
        else lib.makeBinPath (profileBins ++ ["/run/current-system/sw"]) + ":" + systemPath;
    }
    // lib.optionalAttrs (service.irohRelay != null) {ALBEDO_IROH_RELAY = service.irohRelay;};
  daemonEnvironment =
    environment
    // lib.optionalAttrs (pkgs.stdenv.hostPlatform.isDarwin && service.daemonProgram != executable) {
      ALBEDO_BIN = executable;
    };
  # systemd and the CLI's unit renderer reject newlines and NUL in service values.
  homeHasControlCharacters = builtins.match ".*[[:cntrl:]].*" albedoHome != null;
  logPath = "${albedoHome}/daemon.log";
  executable = serviceProgram service.package "albedo";
  escapeSystemdSpecifiers = lib.replaceStrings ["%"] ["%%"];
  quoteSystemdWord = value: "\"${lib.escape ["\\" "\""] (escapeSystemdSpecifiers value)}\"";
  nativeActivation =
    if pkgs.stdenv.hostPlatform.isLinux
    then "reloadSystemd"
    else "setupLaunchAgents";
in {
  options.programs.albedo = {
    enable = lib.mkEnableOption "the albedo terminal client";
    desktop = {
      enable = lib.mkEnableOption "Albedo Desktop";
      package = lib.mkOption {
        type = lib.types.package;
        default = albedoPackages.albedo-desktop;
        defaultText = lib.literalMD "The albedo-desktop package from this flake.";
        description = "Package providing the Albedo Desktop app.";
      };
    };
    skills = lib.mkOption {
      type = lib.types.attrsOf lib.types.path;
      default = {};
      example = lib.literalExpression "{ review = ./skills/review; }";
      description = ''
        Skill directories to link under the Albedo home's skills when the client or
        service is enabled. Each directory must contain SKILL.md, whose frontmatter
        name matches the attribute name. Resources and scripts stay with the skill.
        Use pkgs.writeTextDir "SKILL.md" for inline content. Skill contents
        enter the world-readable Nix store, so do not include secrets.
      '';
    };
    package = lib.mkOption {
      type = lib.types.package;
      default = albedoPackages.albedo;
      defaultText = lib.literalMD "The albedo package from this flake.";
      description = "Package providing the albedo terminal client.";
    };
  };
  options.services.albedo = {
    irohRelay = lib.mkOption {
      type = lib.types.nullOr lib.types.str;
      default = null;
      example = "https://relay.example.org";
      description = "HTTPS relay origin for paired browsers, used until a relay is saved with albedo pair config. Null lets the daemon choose the closest of n0's public relays when pairing first turns on, and keep it.";
    };
    enable = lib.mkEnableOption "the albedo daemon as a login user service";
    # albedo-suite: upstream fixes the home at ~/.albedo.
    home = lib.mkOption {
      type = lib.types.str;
      default = "${config.home.homeDirectory}/.albedo";
      defaultText = lib.literalExpression ''"''${config.home.homeDirectory}/.albedo"'';
      description = "Absolute Albedo home that the service, settings and skills use. Existing data is not moved.";
    };
    enableMcpIntegration = lib.mkOption {
      type = lib.types.bool;
      default = false;
      description = ''
        Whether to add the servers in {option}`programs.mcp.servers` to
        extensions.json `mcp.servers` when {option}`programs.mcp.enable` is
        set. A server of the same name in
        {option}`services.albedo.settings` replaces the imported one entirely.
        A non-empty import also sets `enabled.mcp` unless the settings declare
        it. See docs/home-manager.md for details.
      '';
    };
    settings = lib.mkOption {
      type = lib.types.attrsOf (lib.types.attrsOf jsonFormat.type);
      default = {};
      example = lib.literalExpression ''
        {
          config.active = "local";
          config.providers.local = {
            extension = "openai";
            baseUrl = "http://127.0.0.1:8000/v1";
            protocol = "chat_completions";
            model = "your-served-model";
          };
          extensions.enabled.mcp = true;
          picker.thinking = true;
        }
      '';
      description = ''
        Native JSON objects for config.json, extensions.json, capabilities.json,
        and picker.json in {option}`services.albedo.home`, keyed by basename without .json.
        Activation merges declared values recursively over the existing files.
        Undeclared keys survive, arrays are replaced, and removing a declaration
        leaves its last stored value. Values enter the world-readable Nix store,
        so never put secrets here. Stop the daemon and other Albedo writers
        before activating. See docs/home-manager.md for details.
      '';
    };
    package = lib.mkOption {
      type = lib.types.package;
      default = client.package;
      defaultText = lib.literalExpression "config.programs.albedo.package";
      description = "Package providing bin/albedo daemon --serve.";
    };
    appBundle = lib.mkOption {
      type = lib.types.nullOr lib.types.package;
      default =
        if pkgs.stdenv.hostPlatform.isDarwin
        then pkgs.callPackage ../packages/albedo-app.nix {}
        else null;
      defaultText =
        lib.literalExpression ''
          a static Albedo.app trampoline bundle on macOS, null elsewhere'';
      description = "Application bundle used by the macOS LaunchAgent. Set to null to run the package executable directly.";
    };
    darwinSigningIdentity = lib.mkOption {
      type = lib.types.nullOr lib.types.str;
      default = null;
      example = "Albedo Local Signing";
      description = ''
        Optional macOS Keychain code-signing identity used to sign the installed
        Albedo.app copy after copyApps. Binding TCC to a certificate identity
        lets Full Disk Access and App Management grants survive even toolchain
        rebuilds of Albedo.app.
      '';
    };
    installAppBundle =
      (lib.mkEnableOption ''
        home-manager installation of the application bundle, so the macOS
        LaunchAgent runs it from the stable application directory rather than a
        Nix store path'')
      // {
        default = true;
      };
    darwinProgramPath = lib.mkOption {
      type = lib.types.nullOr lib.types.str;
      default = null;
      example = lib.literalExpression "/Applications/Nix Apps/Albedo.app/Contents/MacOS/albedo";
      description = ''
        Absolute executable path for the macOS LaunchAgent. When set, it takes
        precedence over the configured application bundle.
      '';
    };
    daemonProgram = lib.mkOption {
      type = lib.types.str;
      internal = true;
      default =
        if !pkgs.stdenv.hostPlatform.isDarwin
        then executable
        else if service.darwinProgramPath != null
        then service.darwinProgramPath
        else if service.appBundle == null
        then executable
        else bundleProgram;
      defaultText = lib.literalExpression ''
        services.albedo.darwinProgramPath, else the bundle executable on macOS
        or bin/albedo elsewhere'';
      description = "Program the daemon service runs.";
    };
  };

  options.services.albedo.web = {
    enable = lib.mkEnableOption "the Albedo web gateway as a login user service";
    package = lib.mkOption {
      type = lib.types.package;
      default = service.package;
      defaultText = lib.literalExpression "config.services.albedo.package";
      description = "Package providing albedo-web and its runtime.";
    };
    port = lib.mkOption {
      type = lib.types.port;
      default = 4317;
      description = "Web gateway listening port when bindURL does not specify a port.";
    };
    bindURL = lib.mkOption {
      type = lib.types.nullOr lib.types.str;
      default = null;
      example = "http://0.0.0.0:4317";
      description = ''
        HTTP URL for the web gateway listener. Use an IPv4 address or localhost,
        with an optional port. The address 0.0.0.0 listens on all IPv4 interfaces.
        Null lets the gateway choose its listener from allowedNetworks.
      '';
    };
    noAuth = lib.mkOption {
      type = lib.types.nullOr lib.types.bool;
      default = null;
      description = ''
        Require browser sign-in when false and disable it when true. Null lets
        the gateway require sign-in for non-loopback listeners, public URLs,
        and Tailscale Serve. When sign-in is disabled, any peer that can reach
        the gateway and passes its network filters can control the daemon.
      '';
    };
    allowedNetworks = lib.mkOption {
      type = lib.types.nullOr (lib.types.listOf lib.types.str);
      default = null;
      description = ''
        A nonempty list selects the client networks to serve. An empty list
        serves loopback only and requires a loopback listener. Null uses saved
        networks when present. With no saved networks or bindURL, the gateway
        serves the available tailnet.
      '';
    };
    tailnetHttps = lib.mkOption {
      type = lib.types.bool;
      default = false;
      description = ''
        Serve the gateway through `tailscale serve` on this machine's MagicDNS
        name, so the browser gets an https origin, which notifications and the
        clipboard require. Albedo claims the tailnet's https:443 root at start
        and releases it when the gateway stops, so the root must be free or
        already point at this listener, and Funnel must be off. HTTPS
        certificates must be enabled for the tailnet. A `bindURL`, when set,
        must name localhost, 127.0.0.1 or 0.0.0.0, as `albedo web --tailnet-https`
        requires. With the default network settings the gateway listens on
        0.0.0.0 and admits tailnet addresses, so the tailnet address also
        answers over plain http. An empty `allowedNetworks` serves loopback
        only, which leaves nothing to publish, so the module refuses that pair.
      '';
    };
  };

  config = lib.mkMerge [
    (lib.mkIf client.enable {home.packages = [client.package];})
    (lib.mkIf client.desktop.enable {home.packages = [client.desktop.package];})
    (lib.mkIf bundleFromAppsDirectory {
      # copyApps copies every /Applications entry out of home.packages.
      home.packages = [service.appBundle];
      # home-manager leaves copyApps and setupLaunchAgents unordered, and the
      # agent execs the copy, so the copy has to land before the reload.
      home.activation.albedoAppBundle = lib.hm.dag.entryBetween [nativeActivation] ["copyApps"] ''
        # Ordering only: the LaunchAgent runs the bundle copy made by copyApps.
        ${lib.optionalString (service.darwinSigningIdentity != null) ''
          run /usr/bin/codesign --force --sign ${lib.escapeShellArg service.darwinSigningIdentity} --identifier systems.albedo.daemon ${lib.escapeShellArg "${config.home.homeDirectory}/${appsDirectory}/Albedo.app"}
        ''}
      '';
    })
    (lib.mkIf (client.enable || client.desktop.enable || service.enable) {
      # albedo-suite: relative to the home directory when the Albedo home is inside it.
      home.file = lib.mapAttrs' (name: source:
        lib.nameValuePair "${lib.removePrefix "${config.home.homeDirectory}/" albedoHome}/skills/${name}" {inherit source;})
      client.skills;
    })
    (lib.mkIf (manages || web.enable) {
      assertions = [
        {
          assertion = !manages || unsupportedDocuments == [];
          message = "Unsupported Albedo settings documents: ${lib.concatStringsSep ", " unsupportedDocuments}. Allowed: ${lib.concatStringsSep ", " allowedDocuments}.";
        }
        {
          assertion = service.darwinSigningIdentity == null || bundleFromAppsDirectory;
          message = "services.albedo.darwinSigningIdentity requires macOS with services.albedo.enable, services.albedo.appBundle, services.albedo.installAppBundle, and targets.darwin.copyApps.enable.";
        }
        {
          assertion = !homeHasControlCharacters;
          message = "The albedo service home must not contain control characters.";
        }
        {
          assertion = !pkgs.stdenv.hostPlatform.isDarwin || builtins.match ".*[{}].*" albedoHome == null;
          message = "The albedo service home must not contain braces on macOS.";
        }
        {
          assertion = mcpImportProblems == [];
          message = lib.concatStringsSep "\n" mcpImportProblems;
        }
        {
          assertion =
            !web.enable
            || !web.tailnetHttps
            || (tailnetBind
              != null
              && (
                if tailnetPort == null
                then web.port != 0
                else builtins.match "0+" tailnetPort == null
              ));
          message = "Supervised tailnet HTTPS requires a fixed listener port and a loopback or wildcard IPv4 bind (localhost, 127.0.0.1, or 0.0.0.0).";
        }
        {
          # An empty list is albedo web's --local, which skips the tailnet
          # lookup its claim needs.
          assertion = !(web.enable && web.tailnetHttps && web.allowedNetworks == []);
          message = "services.albedo.web.tailnetHttps needs the tailnet, but allowedNetworks = [] serves loopback only. Drop one of them.";
        }
      ];
      home.activation.checkAlbedoHome = lib.hm.dag.entryBefore ["writeBoundary"] ''
        albedoHome=${lib.escapeShellArg albedoHome}
        if [[ ! -d "$albedoHome" && ( -e "$albedoHome" || -L "$albedoHome" ) ]]; then
          errorEcho "Cannot create albedo home: $albedoHome is not a directory"
          exit 1
        fi
      '';
      home.activation.albedoHome = lib.hm.dag.entryBetween [nativeActivation] ["writeBoundary"] ''
        albedoHome=${lib.escapeShellArg albedoHome}
        if [[ -d "$albedoHome" ]]; then
          :
        elif [[ -e "$albedoHome" || -L "$albedoHome" ]]; then
          errorEcho "Cannot create albedo home: $albedoHome is not a directory"
          exit 1
        else
          run ${pkgs.coreutils}/bin/install -d -m 700 -- "$albedoHome"
        fi
      '';
    })
    (lib.mkIf (manages && documents != {}) {
      home.activation.checkAlbedoSettings = lib.hm.dag.entryBefore ["writeBoundary"] ''
        journal=${lib.escapeShellArg "${albedoHome}/.settings-recovery"}
        # Recovery contents may contain credentials; check only existence.
        if [[ -e "$journal" || -L "$journal" ]]; then
          errorEcho "Pending Albedo settings recovery at $journal; let Albedo finish recovery, stop it, then activate again."
          exit 1
        fi
      '';
      home.activation.albedoSettings = lib.hm.dag.entryBetween [nativeActivation] ["linkGeneration" "albedoHome"] settingsMergeScript;
    })
    (lib.mkIf (web.enable && pkgs.stdenv.hostPlatform.isLinux) {
      systemd.user.services.albedo-web = {
        Unit.Description = "Albedo web gateway";
        Unit.After = lib.optional service.enable "albedo.service";
        Service = {
          Type = "exec";
          ExecStart = ":" + lib.concatMapStringsSep " " quoteSystemdWord webArgs;
          Environment = lib.mapAttrsToList (name: value: quoteSystemdWord "${name}=${value}") environment;
          Restart = "on-failure";
          RestartSec = 3;
          KillMode = "process";
          StandardOutput = "append:${escapeSystemdSpecifiers albedoHome}/web.log";
          StandardError = "append:${escapeSystemdSpecifiers albedoHome}/web.log";
        };
        Install.WantedBy = ["default.target"];
      };
    })
    (lib.mkIf (web.enable && pkgs.stdenv.hostPlatform.isDarwin) {
      launchd.agents.albedo-web = {
        enable = true;
        config = {
          Label = "systems.albedo.web";
          ProgramArguments = webArgs;
          EnvironmentVariables = environment;
          RunAtLoad = true;
          KeepAlive.SuccessfulExit = false;
          AbandonProcessGroup = true;
          StandardOutPath = "${albedoHome}/web.log";
          StandardErrorPath = "${albedoHome}/web.log";
        };
      };
    })
    (lib.mkIf (service.enable && pkgs.stdenv.hostPlatform.isLinux) {
      systemd.user.services.albedo = {
        Unit = {
          Description = "albedo daemon";
          StartLimitIntervalSec = 60;
          StartLimitBurst = 5;
          X-Restart-Triggers = lib.mkIf (documents != {}) (lib.attrValues staticSettings);
        };
        Service = {
          Type = "exec";
          ExecStart = ":${quoteSystemdWord executable} daemon --serve";
          Environment = lib.mapAttrsToList (name: value: quoteSystemdWord "${name}=${value}") environment;
          KillMode = "process";
          Restart = "on-failure";
          RestartSec = 3;
          # Refusals a restart cannot fix: home in use, home upgraded by a
          # newer albedo.
          RestartPreventExitStatus = "75 78";
          TimeoutStopSec = 45;
          StandardOutput = "append:${escapeSystemdSpecifiers logPath}";
          StandardError = "append:${escapeSystemdSpecifiers logPath}";
        };
        Install.WantedBy = ["default.target"];
      };
    })
    (lib.mkIf (service.enable && pkgs.stdenv.hostPlatform.isDarwin) {
      launchd.agents.albedo-daemon = {
        enable = true;
        restartTriggers =
          lib.attrValues staticSettings
          ++ lib.optional (bundleFromAppsDirectory && service.daemonProgram == bundleProgram) service.appBundle
          ++ lib.optional (bundleFromAppsDirectory && service.darwinSigningIdentity != null) (pkgs.writeText "albedo-signing-identity" service.darwinSigningIdentity);
        config = {
          Label = "systems.albedo.daemon";
          AssociatedBundleIdentifiers = lib.mkIf (service.appBundle != null) "systems.albedo.daemon";
          ProgramArguments = [service.daemonProgram "daemon" "--serve"];
          EnvironmentVariables = daemonEnvironment;
          RunAtLoad = true;
          KeepAlive.SuccessfulExit = false;
          AbandonProcessGroup = true;
          ExitTimeOut = 45;
          StandardOutPath = logPath;
          StandardErrorPath = logPath;
        };
      };
    })
  ];
}
