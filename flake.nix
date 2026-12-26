{
  description = "A memory-bounded LSP server for Go";

  inputs.nixpkgs.url = "github:NixOS/nixpkgs/nixpkgs-unstable";
  inputs.nixpkgs-intel-darwin.url = "github:NixOS/nixpkgs/nixpkgs-26.05-darwin";

  outputs =
    {
      self,
      nixpkgs,
      nixpkgs-intel-darwin,
    }:
    let
      systems = [
        "aarch64-darwin"
        "x86_64-darwin"
        "aarch64-linux"
        "x86_64-linux"
      ];
      version = builtins.head (
        builtins.match ''.*const Version = "([^"]+)".*'' (builtins.readFile ./version.go)
      );
    in
    {
      packages = nixpkgs.lib.genAttrs systems (
        system:
        let
          # Nixpkgs 26.11 dropped support for Intel Macs.
          pkgs =
            if system == "x86_64-darwin" then
              nixpkgs-intel-darwin.legacyPackages.${system}
            else
              nixpkgs.legacyPackages.${system};
          golance = pkgs.buildGo127Module {
            pname = "golance";
            inherit version;
            src = self;
            subPackages = [ "cmd/golance" ];
            goSum = ./go.sum;
            vendorHash = "sha256-Y8uRnZyn1O5M1XM1KDgUxk38WmR/ZDz3Er6VvU8GTIs=";
            env.CGO_ENABLED = "0";

            meta = {
              description = "A memory-bounded LSP server for Go";
              homepage = "https://github.com/sivchari/golance";
              license = pkgs.lib.licenses.mit;
              mainProgram = "golance";
            };
          };
        in
        {
          inherit golance;
          default = golance;
        }
      );
    };
}
