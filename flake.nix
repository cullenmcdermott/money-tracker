{
  description = "Money Tracker: dev shell, tests and container image";

  inputs.nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";

  outputs = { self, nixpkgs }:
    let
      inherit (nixpkgs) lib;
      forAll = f: lib.genAttrs [ "aarch64-darwin" "aarch64-linux" "x86_64-linux" ] (system: f nixpkgs.legacyPackages.${system});

      build = pkgs: rec {
        # Go 1.27.5 has security fixes that nixos-unstable (1.27.4) doesn't have yet. The dev shell keeps the stock
        # Go, which comes prebuilt. Once nixpkgs has 1.27.5, the assert says to delete this override.
        go = assert lib.assertMsg (lib.versionOlder pkgs.go_1_27.version "1.27.5") "nixpkgs has Go ${pkgs.go_1_27.version}: replace this override with pkgs.go_1_27";
          pkgs.go_1_27.overrideAttrs rec {
            version = "1.27.5";
            src = pkgs.fetchurl { url = "https://go.dev/dl/go${version}.src.tar.gz"; hash = "sha256-cri6xmlmaxpycG8HA7q/iTbzFhg6/UzcR5rbKlmzR3k="; };
          };

        # importNpmLock reads the hashes in package-lock.json, so there is none to keep here.
        web = pkgs.buildNpmPackage {
          name = "money-tracker-web";
          src = lib.fileset.toSource { root = ./web; fileset = lib.fileset.difference ./web (lib.fileset.maybeMissing ./web/node_modules); };
          npmDeps = pkgs.importNpmLock { npmRoot = ./web; };
          npmConfigHook = pkgs.importNpmLock.npmConfigHook;
          installPhase = "cp -r dist $out";
        };

        # Go cross-compiles, so any machine can build the image for either architecture.
        binary = goarch: (pkgs.buildGoModule.override { inherit go; }) {
          name = "money-tracker"; # one name for every build, so they share one download of the Go modules
          src = lib.fileset.toSource {
            root = ./.;
            fileset = lib.fileset.unions [ ./go.mod ./go.sum ./migrations ./scripts/test.sh (lib.fileset.fileFilter (f: f.hasExt "go") ./.) ];
          };
          vendorHash = "sha256-Hm8M8edNIbxsx4peOEObdJtsjKn8Dhzk769+07CUM+I="; # after a go.sum change: `nix build .#image-amd64` fails and prints the new one
          env.CGO_ENABLED = 0;
          ldflags = [ "-s" "-w" ];
          # buildGoModule sets GOOS and GOARCH to the build machine's, also over env, so the target is set here.
          preBuild = ''
            mkdir -p web && cp -r --no-preserve=mode ${web} web/dist
            export GOOS=linux GOARCH=${goarch}
          '';
          dontStrip = true; # -s -w already did, and a Mac's strip can't read Linux binaries
          # A cross-built binary lands in bin/linux_<arch>; a native one is already in bin.
          postBuild = "mv $GOPATH/bin/linux_${goarch}/* $GOPATH/bin/ 2>/dev/null || true";
          postInstall = "go version -m $out/bin/money-tracker | grep GOARCH=${goarch} && go version -m $out/bin/money-tracker | grep GOOS=linux";
          doCheck = false; # checks.test runs them
        };

        # A script that writes the image to stdout: `$(nix build --print-out-paths .#image-arm64) | docker load`.
        image = goarch: pkgs.dockerTools.streamLayeredImage {
          name = "money-tracker";
          tag = "latest";
          architecture = goarch;
          contents = [ pkgs.dockerTools.caCertificates ];
          # /data holds backups and is owned by the nonroot user; a mounted volume must be writable by uid 65532.
          fakeRootCommands = ''
            mkdir -p etc tmp data
            echo 'nonroot:x:65532:65532:nonroot:/data:/sbin/nologin' > etc/passwd
            chmod 1777 tmp
            chown 65532:65532 data
          '';
          config = {
            Entrypoint = [ "${binary goarch}/bin/money-tracker" ];
            Env = [ "BACKUP_DIR=/data/backups" ];
            User = "65532:65532";
            ExposedPorts."8080/tcp" = { };
            Volumes."/data" = { };
            Labels = {
              "org.opencontainers.image.source" = "https://github.com/cullenmcdermott/money-tracker";
              "org.opencontainers.image.revision" = self.rev or "unknown";
              "org.opencontainers.image.title" = "money-tracker";
            };
          };
        };
      };
    in
    {
      packages = forAll (pkgs: {
        image-amd64 = (build pkgs).image "amd64";
        image-arm64 = (build pkgs).image "arm64";
      });

      # vet and the whole test suite, with the image's Go and a throwaway Postgres.
      checks = forAll (pkgs: {
        test = ((build pkgs).binary pkgs.go.GOARCH).overrideAttrs (old: {
          nativeBuildInputs = old.nativeBuildInputs ++ [ (lib.getBin pkgs.postgresql_17) ];
          __darwinAllowLocalNetworking = true;
          buildPhase = "runHook preBuild; unset GOOS GOARCH; sh scripts/test.sh";
          installPhase = "touch $out";
        });
      });

      # NoCC and getBin: nothing here needs a C compiler, and postgresql's dev output would bring in LLVM.
      devShells = forAll (pkgs: {
        default = pkgs.mkShellNoCC {
          packages = with pkgs; [ go_1_27 nodejs_24 just watchexec (lib.getBin postgresql_17) (lib.getBin poppler-utils) ];
        };
      });
    };
}
