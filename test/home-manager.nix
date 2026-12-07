{
  # keep-sorted start
  inputs,
  pkgs,
  suitePackages,
  # keep-sorted end
}: let
  inherit (pkgs) lib;

  stubAlbedo = pkgs.writeShellScriptBin "albedo" "exit 0";
  # Evaluation never needs the real client build.
  module = import ../nix/home-manager.nix {
    suitePackages =
      suitePackages
      // {
        albedo-defaults = stubAlbedo;
        albedo-patched = stubAlbedo;
      };
  };

  mkHome = settings:
    inputs.home-manager.lib.homeManagerConfiguration {
      inherit pkgs;
      modules = [
        module
        {
          home.username = "fixture";
          home.homeDirectory = "/tmp/albedo-suite-home";
          home.stateVersion = "26.05";
        }
        settings
      ];
    };

  disabled = mkHome {};
  minimal = mkHome {programs.albedo.enable = true;};
  configured = mkHome {
    programs.albedo = {
      enable = true;
      environment.PUBLIC_VALUE = "spaces and $literal";
    };
    services.albedo = {
      settings.config = {
        active = "fixture";
        providers.fixture = {
          extension = "codex";
          model = "fixture";
          protocol = "responses";
        };
      };
      mcp = {
        enable = true;
        servers.fixture = {
          command = "/bin/fixture";
          description = "Load for fixture documentation.";
          idleTimeoutMs = 0;
          secretFiles.API_KEY = "/run/user/12345/albedo-secret";
        };
      };
      formatter.enable = true;
      linter.enable = true;
      lsp.enable = true;
    };
  };
  iconified = mkHome {
    programs.albedo = {
      enable = true;
      icons.brand = "*";
    };
  };
  unknownActiveProvider = mkHome {
    programs.albedo.enable = true;
    services.albedo.settings.config.active = "missing";
  };
  conflicting = name:
    mkHome {
      programs.albedo.enable = true;
      services.albedo.settings.extensions.enabled.${name} = true;
    };
  invalidEnvironmentName = mkHome {
    programs.albedo = {
      enable = true;
      environment."BAD-NAME" = "x";
    };
  };
  defaultIdleServer = mkHome {
    programs.albedo.enable = true;
    services.albedo.mcp.servers.plain.command = "/bin/fixture";
  };
  secretServer = secret:
    mkHome {
      programs.albedo.enable = true;
      services.albedo.mcp.servers.fixture = {
        command = "/bin/fixture";
        secretFiles.KEY = secret;
      };
    };

  assertionsPass = home: let
    assertions = home.config.assertions;
    checked =
      builtins.tryEval (builtins.deepSeq assertions
        (lib.all (item: item.assertion) assertions));
  in
    checked.success && checked.value;

  evaluates = value: (builtins.tryEval (builtins.deepSeq value true)).success;
  settingsScript = home: home.config.home.activation.albedoSettings.data;
in
  lib.runTests {
    # keep-sorted start block=yes newline_separated=yes
    testClientAloneManagesSettingsWithDaemonGuard = {
      expr =
        lib.hasInfix "albedo-settings-guard" minimal.config.home.activation.checkAlbedoDaemon.data
        && lib.hasInfix "/tmp/albedo-suite-home/.local/share/albedo/extensions.json" (settingsScript minimal)
        && !(minimal.config.systemd.user.services ? albedo);
      expected = true;
    };

    testConfiguredConfigurationIsValid = {
      expr = assertionsPass configured;
      expected = true;
    };

    testConflictingEnableFlagsAreRejected = {
      expr = lib.all (name: !evaluates (conflicting name).config.services.albedo.settings) ["formatter" "linter" "lsp" "mcp"];
      expected = true;
    };

    testDefaultRuntimeDirectory = {
      expr = minimal.config.home.sessionVariables.ALBEDO_HOME == "/tmp/albedo-suite-home/.local/share/albedo";
      expected = true;
    };

    testDisabledIsInert = {
      expr =
        !(disabled.config.home.activation ? albedoSettings)
        && !(disabled.config.home.activation ? checkAlbedoDaemon)
        && !(disabled.config.home.sessionVariables ? ALBEDO_HOME);
      expected = true;
    };

    testIconsAreOptIn = {
      expr = !(minimal.config.programs.albedo.environment ? ALBEDO_ICONS_FILE);
      expected = true;
    };

    testIconsWriteTheirFile = {
      expr = lib.hasSuffix "-albedo-icons.json" iconified.config.programs.albedo.environment.ALBEDO_ICONS_FILE;
      expected = true;
    };

    testInstructionsAreOptIn = {
      expr = !(minimal.config.home.file ? ".agents/APPEND_SYSTEM.md");
      expected = true;
    };

    testInvalidEnvironmentNameIsRejected = {
      expr = !assertionsPass invalidEnvironmentName;
      expected = true;
    };

    testLinterIsOptIn = {
      expr = !minimal.config.services.albedo.linter.enable;
      expected = true;
    };

    testLspIsOptIn = {
      expr = !minimal.config.services.albedo.lsp.enable;
      expected = true;
    };

    testMcpIdleCleanupDefaultsToOneMinute = {
      expr = minimal.config.services.albedo.mcp.idleTimeoutMs;
      expected = 60000;
    };

    testMcpServerIdleTimeoutIsOptional = {
      expr =
        configured.config.services.albedo.mcp.servers.fixture.idleTimeoutMs
        == 0
        && defaultIdleServer.config.services.albedo.mcp.servers.plain.idleTimeoutMs == null;
      expected = true;
    };

    testMinimalConfigurationIsValid = {
      expr = assertionsPass minimal;
      expected = true;
    };

    testProvidersDocumentIsConditional = {
      expr =
        lib.hasInfix "/config.json" (settingsScript configured)
        && !lib.hasInfix "/config.json" (settingsScript minimal);
      expected = true;
    };

    testStorePathsAsSecretsAreRejected = {
      expr = lib.all (secret: !evaluates (secretServer secret).config.services.albedo.mcp.servers) [./home-manager.nix "${stubAlbedo}/bin/albedo"];
      expected = true;
    };

    testUnknownActiveProviderIsRejected = {
      expr = !assertionsPass unknownActiveProvider;
      expected = true;
    };

    testWrappedPackageIsInstalled = {
      expr = let
        package = configured.config.programs.albedo.package;
      in
        package.name == "albedo-wrapped" && lib.elem (toString package) (map toString configured.config.home.packages);
      expected = true;
    };
    # keep-sorted end
  }
