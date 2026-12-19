{
  config,
  lib,
  pkgs,
  ...
}: let
  cfg = config.services.sorana;
  format = pkgs.formats.yaml {};
  configFile = format.generate "sorana.yaml" cfg.settings;
  stateDir = "/var/lib/sorana";

  # Runs a sorana CLI command (`matrix login`, `config check`, `models
  # fetch`) as the service user with the service's config and environment
  # files, attached to the terminal.
  admin = pkgs.writeShellApplication {
    name = "sorana-admin";
    text = ''
      exec systemd-run --quiet --pty --wait --collect --service-type=exec \
        --uid=${cfg.user} --gid=${cfg.group} \
        --working-directory=${stateDir} \
        --setenv=HOME=${stateDir} \
        --setenv=SORANA_CONFIG=/etc/sorana/config.yaml \
        ${lib.concatMapStringsSep " " (f: "-p EnvironmentFile=${f}") cfg.environmentFiles} \
        ${lib.getExe cfg.package} "$@"
    '';
  };
in {
  options.services.sorana = {
    enable = lib.mkEnableOption "the Sorana voice engine daemon";

    package = lib.mkOption {
      type = lib.types.package;
      description = "The sorana package.";
    };

    user = lib.mkOption {
      type = lib.types.str;
      default = "sorana";
      description = "User the daemon runs as. Its state lives in ${stateDir}.";
    };

    group = lib.mkOption {
      type = lib.types.str;
      default = "sorana";
      description = ''
        Group the daemon runs as. The Agent socket is open to this group, so
        add local Agent users to it.
      '';
    };

    settings = lib.mkOption {
      type = format.type;
      default = {};
      description = ''
        The daemon config (see `sorana config dump`). Secrets are never
        written here: reference them as `{env = "NAME";}` with
        `environmentFiles`, or as `{file = "/path";}` readable by the
        service user.
      '';
    };

    environmentFiles = lib.mkOption {
      type = lib.types.listOf lib.types.path;
      default = [];
      description = ''
        systemd EnvironmentFile entries, read as root before the daemon
        starts, for secrets the config references with `env`.
      '';
    };
  };

  config = lib.mkIf cfg.enable {
    services.sorana.settings = {
      socket = {
        path = lib.mkDefault "/run/sorana/agent.sock";
        group = lib.mkDefault cfg.group;
      };
      models.cache_dir = lib.mkDefault "${stateDir}/models";
    };

    users.users = lib.mkIf (cfg.user == "sorana") {
      sorana = {
        isSystemUser = true;
        group = cfg.group;
        home = stateDir;
      };
    };
    users.groups = lib.mkIf (cfg.group == "sorana") {sorana = {};};

    environment.etc."sorana/config.yaml".source = configFile;
    environment.systemPackages = [cfg.package admin];

    systemd.services.sorana = {
      description = "Sorana voice engine";
      wantedBy = ["multi-user.target"];
      wants = ["network-online.target"];
      after = ["network-online.target"];
      restartTriggers = [configFile];
      environment = {
        HOME = stateDir;
        SORANA_CONFIG = "/etc/sorana/config.yaml";
      };
      serviceConfig = {
        ExecStart = "${lib.getExe cfg.package} serve -config /etc/sorana/config.yaml";
        # SIGHUP reloads Principals and the remote listener's certificates.
        ExecReload = "${pkgs.coreutils}/bin/kill -HUP $MAINPID";
        # The daemon ends every Session in order on SIGTERM within
        # sessions.shutdown (15 s by default).
        TimeoutStopSec = lib.mkDefault 30;
        Restart = "on-failure";
        RestartSec = 2;
        User = cfg.user;
        Group = cfg.group;
        EnvironmentFile = cfg.environmentFiles;
        StateDirectory = "sorana";
        StateDirectoryMode = "0700";
        RuntimeDirectory = "sorana";
        RuntimeDirectoryMode = "0750";
        UMask = "0077";

        # Real-time audio: 20 ms frames must not wait behind batch work.
        CPUWeight = lib.mkDefault 1000;
        IOWeight = lib.mkDefault 1000;
        Nice = lib.mkDefault (-10);

        NoNewPrivileges = true;
        ProtectSystem = "strict";
        ProtectHome = true;
        PrivateTmp = true;
        PrivateDevices = true;
        ProtectKernelTunables = true;
        ProtectKernelModules = true;
        ProtectKernelLogs = true;
        ProtectControlGroups = true;
        ProtectClock = true;
        ProtectHostname = true;
        RestrictNamespaces = true;
        RestrictRealtime = true;
        RestrictSUIDSGID = true;
        LockPersonality = true;
        RestrictAddressFamilies = ["AF_UNIX" "AF_INET" "AF_INET6" "AF_NETLINK"];
        SystemCallArchitectures = "native";
        # No "~@privileged": it denies fchownat, which hands the socket to
        # the group. The empty capability set already rules out privileged
        # use.
        SystemCallFilter = ["@system-service"];
        CapabilityBoundingSet = "";
      };
    };
  };
}
