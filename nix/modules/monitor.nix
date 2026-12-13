{self, ...}: {
  perSystem = {
    # keep-sorted start
    pkgs,
    upstreamPkgs,
    # keep-sorted end
    ...
  }: let
    inherit (builtins) readFile replaceStrings;
    inherit (pkgs.lib) assertMsg getExe hasInfix;
    inherit (pkgs) runCommand writeTextFile;

    # The kernel's interpreter, which the monitor's tests also use.
    python = upstreamPkgs.python315;
    script = readFile ../../scripts/albedo-monitor.py;
    cliLine = "ALBEDO_CLI = \"albedo\"";

    monitor = assert assertMsg (hasInfix cliLine script) "scripts/albedo-monitor.py no longer sets ${cliLine}";
      writeTextFile {
        name = "albedo-monitor";
        destination = "/bin/albedo-monitor";
        executable = true;
        meta.mainProgram = "albedo-monitor";
        text = ''
          #!${python}/bin/python3
          ${replaceStrings [cliLine] ["ALBEDO_CLI = \"${getExe self.packages.${pkgs.stdenv.hostPlatform.system}.albedo-defaults}\""] script}
        '';
      };
  in {
    packages.albedo-monitor = monitor;

    checks.monitor =
      runCommand "albedo-monitor-tests" {
        nativeBuildInputs = [python];
        ALBEDO_MONITOR_SOURCE = ../../scripts/albedo-monitor.py;
        PYTHONDONTWRITEBYTECODE = "1";
      } ''
        python3 -m unittest discover -s ${../../test} -p monitor_test.py -v

        # Checks the packaged entry point without a daemon.
        ${getExe monitor} --home "$TMPDIR/absent" > snapshot.json
        python3 - <<'PY'
        import json

        with open("snapshot.json", encoding="utf-8") as stream:
            snapshot = json.load(stream)

        assert snapshot["online"] is False
        assert snapshot["error"] == "daemon_not_running"
        PY

        touch "$out"
      '';
  };
}
