{
  # keep-sorted start
  inputs,
  self,
  # keep-sorted end
  ...
}: {
  perSystem = {
    # keep-sorted start
    pkgs,
    system,
    # keep-sorted end
    ...
  }: let
    inherit
      (builtins)
      # keep-sorted start
      attrNames
      fromJSON
      readFile
      # keep-sorted end
      ;
    inherit
      (pkgs.lib)
      # keep-sorted start
      concatMapStrings
      concatMapStringsSep
      filter
      makeBinPath
      optionalString
      recursiveUpdate
      # keep-sorted end
      ;
    inherit
      (pkgs)
      # keep-sorted start
      makeBinaryWrapper
      runCommand
      symlinkJoin
      # keep-sorted end
      ;

    # Upstream's inputs stay on upstream's lock, so its fixed-output hashes hold.
    upstream = inputs.albedo;
    pin = fromJSON (readFile ../../upstream/pin.json);

    toolPath = makeBinPath [
      # keep-sorted start
      pkgs.rtk
      self.packages.${system}.albedo-fff
      # keep-sorted end
    ];

    license = import ../albedo-license.nix {inherit (pkgs) lib;};

    # Pristine upstream plus both overlays: the tree upstream's flake builds.
    # The checksums guard the files the overlays replace against upstream drift.
    source = assert upstream.rev == pin.rev && upstream.narHash == pin.narHash;
      runCommand "albedo-suite-source" {} ''
        cp -r ${upstream} $out
        chmod -R u+w $out
        cd $out
        sha256sum --check --quiet ${../../upstream/server.sha256} ${../../upstream/client.sha256}
        cp -r --no-preserve=mode ${../../src/server}/. ${../../src/client}/. .
      '';

    # Upstream's flake evaluated from that tree (import from derivation). Its
    # mkFlake gains one module, which exports the per-library builds the suite
    # tests link.
    built = let
      inherit (upstream.inputs) flake-parts;
      exports.perSystem = {workspaceLibraries, ...}: {
        legacyPackages.albedoSuite = {inherit workspaceLibraries;};
      };
      flakeInputs =
        upstream.inputs
        // {
          self =
            built
            // {
              inputs = flakeInputs;
              outPath = source;
            };
          flake-parts = recursiveUpdate flake-parts {
            lib.mkFlake = args: module: flake-parts.lib.mkFlake args {imports = [module exports];};
          };
        };
    in
      (import "${source}/flake.nix").outputs flakeInputs;
    upstreamPackages = built.packages.${system};
    inherit (built.legacyPackages.${system}.albedoSuite) workspaceLibraries;
    upstreamPkgs = upstream.inputs.nixpkgs.legacyPackages.${system};

    # The suite ships neither the iMessage bridge nor the browser client.
    daemon =
      (upstreamPackages.daemon.override (args: {
        # The photon extension stays, without the bridge's Python dependencies.
        resources =
          args.resources
          // {
            albedo_ext_photon = removeAttrs args.resources.albedo_ext_photon ["env"];
          };
      })).overrideAttrs (old: {
        meta = old.meta // {inherit license;};
        postInstall =
          (old.postInstall or "")
          + ''
            wrapProgram "$out/bin/albedo-daemon" --prefix PATH : ${toolPath}
          '';
      });

    client = showDiffs:
      upstreamPackages.albedo-client.overrideAttrs (old: {
        # Only the cmd packages' tests run here; the suite adds the rest. The
        # readers of ALBEDO_TEST_DAEMON are cli/internal/storage and
        # cli/test/e2e, which no derivation here builds, so the client does
        # not wait for the server.
        ALBEDO_TEST_DAEMON = "";
        # Upstream skips Go tests in this package; the suite's run here.
        doCheck = true;
        meta = old.meta // {inherit license;};
        nativeCheckInputs = (old.nativeCheckInputs or []) ++ [pkgs.zoxide];
        postPatch =
          (old.postPatch or "")
          + optionalString (!showDiffs) ''
            substituteInPlace cli/internal/tui/chat.go --replace-fail "DisplayFlags{Diffs: true}" "DisplayFlags{}"
            rm cli/internal/tui/default_diffs_test.go
          ''
          + ''
            # Test exchanges are checked against the contract the suite serves.
            install -Dm644 ${source}/docs/openapi.yaml docs/openapi.yaml
            # Fixtures the Go tests share with other languages' tests, which
            # upstream's client source no longer carries since it skips them.
            install -Dm644 -t test/fixtures ${source}/test/fixtures/{artifact-message-limit,pairing-invitations}.json
            mkdir -p apps/albedo/test/fixtures
            cp -r --no-preserve=mode ${source}/apps/albedo/test/fixtures/{build-digest,search} apps/albedo/test/fixtures/
            # The packages tested here must not need the daemon blanked above.
            if grep -rl ALBEDO_TEST_DAEMON cli/cmd cli/internal/{app,cli,config,daemon,webui,terminal,tui}; then exit 1; fi
          '';
        # gomod2nix's goCheckHook without its -trimpath removal: tests keep
        # buildPhase's flags, so they reuse its objects instead of recompiling
        # every package without it.
        checkPhase = ''
          runHook preCheck
          for pkg in $(getGoDirs test); do
            buildGoDir test "$pkg"
          done
          runHook postCheck
        '';
        postCheck =
          (old.postCheck or "")
          + ''
            # The whole daemon package: a test without a name filter cannot be
            # left out of every check.
            go test ./internal/app ./internal/cli ./internal/currency ./internal/daemon ./internal/webui -count=1
            # One run links each test binary once; a prefix may name tests in
            # several packages, as TestProp names every property test.
            go test ./internal/config ./internal/tui ./internal/tui/chrome -run '^(TestAccountAvailability|TestActivity|TestAgentsGlance|TestBase16|TestComposerScope|TestContext|TestOpenCodeGo|TestProp|TestProviderAvailability|TestQuota|TestSessionListCostLeftOfAge|TestSessionViewerTotalCostTopRight|TestSuiteEscape|TestToolImages|TestTurnNotify|TestUsage|TestVim|TestZed|TestZoxide${optionalString showDiffs "|TestDefaultDiffVisibility$"})' -count=1 -v
          '';
      });

    # License files from each component's dependency sources, kept apart from
    # the builds so collecting them never rebuilds a component.
    collectNotices = name: roots:
      runCommand "albedo-${name}-dependency-notices" {} ''
        ${concatMapStrings (root: ''
            (
              cd ${root}
              find -L . -type f \( -iname 'license*' -o -iname 'copying*' -o -iname 'notice*' -o -iname 'copyright*' \) -print0 | while IFS= read -r -d "" notice; do
                install -Dm644 "$notice" "$out/${baseNameOf root}/$notice"
              done
            )
          '')
          roots}
      '';
    manifest = fromTOML (readFile "${source}/apps/albedo/manifest.toml");
    # The Hex packages the daemon locks, unpacked as Gleam stages them.
    hexSources = runCommand "albedo-hex-sources" {} ''
      ${(upstreamPkgs.callPackage "${source}/nix/packages/gleam-deps.nix" {} manifest).stage}
      mv build/packages $out
    '';

    # Whole-suite notices and the source links sit in a symlink wrapper, so
    # editing docs, tests or Nix outside a component's inputs reuses its build.
    withSuiteNotices = notices: package:
      symlinkJoin {
        inherit (package) name;
        paths = [package];
        postBuild = ''
          doc="$out/share/doc/albedo-suite"
          mkdir -p "$doc/source" "$doc/LICENSES"
          cp -r ${notices} "$doc/dependency-notices"
          cp ${../../LICENSE} "$doc/LICENSE"
          cp ${../../THIRD_PARTY_NOTICES.md} "$doc/THIRD_PARTY_NOTICES.md"
          cp -r --no-preserve=mode ${../../LICENSES}/. "$doc/LICENSES"
          cp ${../../docs/package-sources.md} "$doc/SOURCE.md"
          cp ${upstream}/native/render/fonts/JetBrainsMono-OFL.txt "$doc/LICENSES/JetBrainsMono-OFL.txt"
          ln -s ${self.outPath} "$doc/source/suite"
          ln -s ${upstream} "$doc/source/upstream"
        '';
        passthru =
          (package.passthru or {})
          // {
            unwrapped = package;
            inherit (package) version;
          };
        meta = package.meta // {inherit license;};
      };

    suiteAlbedo = {
      # keep-sorted start
      showDiffs,
      suiteNotices ? true,
      # keep-sorted end
    }: let
      notices = name: roots: package:
        if suiteNotices
        then withSuiteNotices (collectNotices name roots) package
        else package;
      clientBuild = client showDiffs;
      components = {
        client = notices "client" [clientBuild.vendorEnv] clientBuild;
        server = notices "server" [hexSources "${source}/vendor"] daemon;
        render = notices "render" [upstreamPackages.render.cargoDeps] upstreamPackages.render;
      };
      launch = "--set-default ALBEDO_DAEMON ${components.server}/bin/albedo-daemon";
    in
      symlinkJoin {
        pname = "albedo-suite";
        inherit (daemon) version;
        paths = [components.client components.server];
        nativeBuildInputs = [makeBinaryWrapper];
        # Upstream's composite, without the web UI and the iMessage bridge.
        postBuild = ''
          for name in albedo albedo-{acp,tui,web}; do
            rm $out/bin/$name
            makeBinaryWrapper ${components.client}/bin/$name $out/bin/$name --inherit-argv0 ${launch}
          done
          makeBinaryWrapper ${components.client}/libexec/albedo/albedo-server $out/bin/albedo-server ${launch}
        '';
        passthru =
          components
          // {
            inherit source upstream;
            daemon = components.server;
            # Upstream's kernel test environment: pytest, xdist and hypothesis
            # for its E2E scenarios.
            testPython = upstreamPackages.albedo-kernel-python-test;
            # The kernel's locked wheels, which loopback SSH scenarios install
            # offline.
            uvTestWheels = upstreamPackages.albedo-kernel-python.testWheels;
            # Upstream's Gleam lint, built from the overlaid tree so the suite's
            # reviewed registrations count.
            lint = upstreamPackages.albedo-lint;
            # Upstream's complexipy check over the overlaid Python.
            pythonComplexity = built.checks.${system}.python-complexity;
          }
          # The same composite without suite notices, which link the whole
          # tree, so E2E checks survive docs, test and Nix edits.
          // pkgs.lib.optionalAttrs suiteNotices {
            withoutSuiteNotices = suiteAlbedo {
              inherit showDiffs;
              suiteNotices = false;
            };
          };
        meta = daemon.meta // {inherit license;};
      };

    # The suite and upstream daemon tests compile as their own package against
    # upstream's per-library builds and the Hex packages the daemon's manifest
    # locks, dev dependencies included.
    serverTests = let
      inherit (pkgs.lib) fileset removeSuffix;
      suiteTests = [
        # keep-sorted start
        "suite_account_availability_test"
        "suite_agents_glance_test"
        "suite_bridge_test"
        "suite_catalog_prices_test"
        "suite_codex_error_test"
        "suite_lazy_mcp_test"
        "suite_memory_headings_test"
        "suite_memory_index_property_test"
        "suite_memory_index_test"
        "suite_opencode_go_test"
        "suite_prompt_docs_test"
        "suite_quota_discovery_test"
        "suite_quota_poll_test"
        "suite_quota_startup_test"
        "suite_quota_test"
        "suite_session_cost_test"
        "suite_tool_count_test"
        "suite_usage_profile_overflow_test"
        "suite_usage_profile_test"
        "suite_zed_callback_prop_test"
        "suite_zed_login_test"
        "suite_zed_prop_test"
        "suite_zed_test"
        # keep-sorted end
      ];
      # The listed mains, with the helpers they import, which need no main.
      testSources = fileset.toSource {
        root = ../../test;
        fileset = fileset.unions (map (name: ../../test + "/${name}") (map (module: "${module}.gleam") suiteTests
          ++ [
            # keep-sorted start
            "albedo_zed_callback_prop.erl"
            "albedo_zed_login_test.erl"
            "albedo_zed_prop.erl"
            "suite_quota_fixtures.gleam"
            # keep-sorted end
          ]));
      };
      propertySources = fileset.toSource {
        root = ../../test/proptest;
        fileset = fileset.fileFilter (file: file.hasExt "gleam" || file.hasExt "erl" || file.name == "fake_mcp_record.py") ../../test/proptest;
      };
      propertyModules = map (removeSuffix ".gleam") (filter (pkgs.lib.hasSuffix "_prop.gleam") (attrNames (builtins.readDir ../../test/proptest)));
      hex = upstreamPackages.workspace-hex;
      # The path dependencies the daemon's manifest locks, by package name.
      libraries = map (p: {
        inherit (p) name;
        library = workspaceLibraries.${pkgs.lib.removePrefix "../../" p.path};
      }) (filter (p: p.source == "local") manifest.packages);
      otpNames = pkgs.lib.escapeShellArg (concatMapStringsSep "," (p: "${p.name}=${p.otp_app}") (filter (p: p ? otp_app && p.otp_app != p.name) manifest.packages));
    in
      runCommand "albedo-server-tests" {
        nativeBuildInputs = [
          # keep-sorted start
          upstreamPkgs.beam.packages.erlang_29.erlang
          upstreamPkgs.gleam
          upstreamPkgs.python3
          # keep-sorted end
        ];
      } ''
        export HOME="$TMPDIR/home"
        lib="$TMPDIR/lib"
        tests="$TMPDIR/suite-tests"
        mkdir -p "$HOME" "$lib" "$tests/src"
        ln -s ${hex}/*/ "$lib/"
        ${concatMapStrings (l: "ln -s ${l.library} \"$lib/${l.name}\"\n") libraries}
        # gleeunit 1.11 lists its dev-only `testhelper`, which Hex does not
        # ship, among the applications every test main starts.
        rm "$lib/gleeunit"
        cp -r --no-preserve=mode ${hex}/gleeunit "$lib/gleeunit"
        sed -z -i 's/,[[:space:]]*testhelper\]/]/' "$lib/gleeunit/ebin/gleeunit.app"

        cp -r --no-preserve=mode ${source} source
        cd source/apps/albedo
        # The daemon compiles as the shipment compiles it, priv/python included.
        rm priv/python
        cp -r ../../python priv/python
        gleam compile-package --target erlang --no-dev --package . --out "$lib/albedo" --lib "$lib" --otp-app-names ${otpNames}

        # The tests depend on the daemon and on its direct dependencies.
        grep -q '^name = "albedo"$' gleam.toml
        grep -q '^\[dependencies\]$' gleam.toml
        sed -e 's/^name = "albedo"$/name = "albedo_suite_tests"/' -e 's/^\[dependencies\]$/&\nalbedo = ">= 0.0.0"/' gleam.toml >"$tests/gleam.toml"
        # Upstream's tests compile against the overlaid source; the suite's go
        # in after them, so a shared name keeps the suite's.
        cp -r test "$tests/test"
        cp -r --no-preserve=mode ${testSources}/. ${propertySources}/. "$tests/test"
        # The lazy MCP properties start this server by its relative path.
        cp ${propertySources}/fake_mcp_record.py test/fake_mcp_record.py
        gleam compile-package --target erlang --package "$tests" --out "$lib/albedo_suite_tests" --lib "$lib" --otp-app-names ${otpNames}

        # Each main runs in its own VM, all at once; logs print in list order.
        # PROPTEST_COUNT scales each property's cases; longer runs use
        # scripts/proptest-server.sh.
        export PROPTEST_COUNT=20
        failed=0
        run_mains() {
          local pids=() module status i
          for module in "$@"; do
            # compile-package writes no albedo@@main; this is its run/1.
            erl -pa "$lib"/*/ebin -noshell -eval "io:setopts(user, [binary, {encoding, utf8}]), io:setopts(standard_error, [{encoding, utf8}]), {ok, _} = application:ensure_all_started(albedo), $module:main(), halt(0)." >"$TMPDIR/$module.log" 2>&1 &
            pids+=("$!")
          done
          for i in "''${!pids[@]}"; do
            module=''${*:i+1:1}
            status=0
            wait "''${pids[$i]}" || status=$?
            echo "$module exited with $status"
            cat "$TMPDIR/$module.log"
            ((status == 0)) || failed=1
          done
        }
        # The suite tests have tight deadlines, so the property VMs start only
        # after they finish.
        run_mains ${toString suiteTests}
        run_mains ${toString propertyModules}
        ((failed == 0))
        touch $out
      '';
  in {
    packages = {
      # keep-sorted start
      albedo-defaults = suiteAlbedo {showDiffs = true;};
      albedo-patched = suiteAlbedo {showDiffs = false;};
      default = self.packages.${system}.albedo-defaults;
      # keep-sorted end
    };

    checks = {
      # keep-sorted start
      server-tests = serverTests;
      source-baseline = source;
      # keep-sorted end
    };
  };

  flake.overlays.default = final: _: {
    inherit
      (self.packages.${final.stdenv.hostPlatform.system})
      # keep-sorted start
      albedo-defaults
      albedo-fff
      albedo-mcp-launcher
      albedo-monitor
      albedo-patched
      albedo-settings-guard
      # keep-sorted end
      ;
  };
}
