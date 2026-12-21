import { defineRailway, github, preserve, project, service, volume } from "railway/iac";

export default defineRailway(() => {
    // Volume auto-backups require Railway Pro plan; data resides on /data with manual backup support.
    const botsData = volume("bots-data", {
        sizeMB: 1024,
        region: "asia-southeast1-eqsg3a",
    });

    const bots = service("bots", {
        source: github("liria24/bots", {
            branch: "main",
        }),
        build: {
            builder: "DOCKERFILE",
            dockerfilePath: "Dockerfile",
        },
        deploy: {
            healthcheckPath: "/health",
            drainingSeconds: 30,
            overlapSeconds: 0,
            sleepApplication: false,
            restartPolicyType: "ON_FAILURE",
            restartPolicyMaxRetries: 5,
            multiRegionConfig: {
                "asia-southeast1-eqsg3a": {
                    numReplicas: 1,
                },
            },
        },
        networking: {
            customDomains: {
                "discord.liria.me": {
                    port: 8080,
                },
            },
        },
        volumeMounts: {
            "/data": botsData,
        },
        variables: {
            RAILWAY_RUN_UID: "0",
            RAILWAY_DEPLOYMENT_DRAINING_SECONDS: "30",
            DATA_DIR: "/data",
            GOMEMLIMIT: "512MiB",
            PUBLIC_BASE_URL: "https://discord.liria.me",
            OIDC_AUDIENCE: "https://discord.liria.me",
            VRCITEMS_MODE: "active",
            VOICEVOX_VVM_TIER: "commercial",
            OWNER_GUILD_ID: "1129636085207683092",
            LIRIA_DISCORD_TOKEN: preserve(),
            LIRIA_OWNER_USER_IDS: preserve(),
            VRCITEMS_DISCORD_TOKEN: preserve(),
            VRCITEMS_CLIENT_ID: preserve(),
            VRCITEMS_CLIENT_SECRET: preserve(),
            TTS_DISCORD_TOKEN: preserve(),
            OAUTH_STATE_SECRET: preserve(),
            OIDC_SERVICES_JSON: preserve(),
            OIDC_SERVICES_FILE: preserve(),
            TELEMETRY_BEARER_TOKEN: preserve(),
            ALLOWED_GUILD_IDS: preserve(),
            LOG_LEVEL: preserve(),
            VRCITEMS_BLOCKED_SHOPS: preserve(),
            VRCITEMS_BLOCKED_ITEMS: preserve(),
            VRCITEMS_USE_SHARD_MANAGER: preserve(),
            VRCITEMS_SHARDS: preserve(),
        },
    });

    return project("bots", {
        resources: [
            botsData,
            bots,
        ],
    });
});
