import { defineRailway, github, image, preserve, project, service, volume } from "railway/iac";

export default defineRailway(() => {
    // Phase-1 IaC keeps legacy services declared non-destructively until KV migration & DNS cutover complete.
    const legacyDiscordVolume = volume("discord-bot-volume-OMmu", {
        sizeMB: 500,
        region: "asia-southeast1-eqsg3a",
        allowOnlineResize: true,
        alerts: {
            usage: { "80": {}, "95": {}, "100": {} },
        },
    });

    const legacyVrcVolume = volume("vrc-item-bot-booth-volume", {
        sizeMB: 5000,
        region: "asia-southeast1-eqsg3a",
        allowOnlineResize: true,
        alerts: {
            usage: { "80": {}, "95": {}, "100": {} },
        },
    });

    const legacyDiscord = service("discord", {
        build: {
            buildEnvironment: "V3",
            builder: "RAILPACK",
        },
        deploy: {
            runtime: "V2",
            drainingSeconds: 0,
            overlapSeconds: 0,
            sleepApplication: true,
            ipv6EgressEnabled: false,
            useLegacyStacker: false,
            multiRegionConfig: {
                "asia-southeast1-eqsg3a": { numReplicas: 1 },
            },
        },
        networking: {
            customDomains: {
                "discord.liria.me": {},
            },
        },
        volumeMounts: {
            "/app/data": legacyDiscordVolume,
        },
        variables: {
            DISCORD_CLIENT_ID: preserve(),
            DISCORD_INSTALL_LINK: preserve(),
            DISCORD_TOKEN: preserve(),
            EMAIL_MONITOR: preserve(),
            KEY: preserve(),
            MEMORY_MONITOR: preserve(),
            SQLITE_DB_PATH: preserve(),
        },
    });

    const legacyVrcItem = service("vrc-item-bot-booth", {
        source: github("liria24/vrc-item-bot-booth", {
            branch: "main",
            checkSuites: false,
        }),
        build: {
            buildEnvironment: "V3",
            builder: "RAILPACK",
        },
        deploy: {
            runtime: "V2",
            ipv6EgressEnabled: false,
            useLegacyStacker: false,
            multiRegionConfig: {
                "asia-southeast1-eqsg3a": { numReplicas: 1 },
            },
        },
        networking: {
            serviceDomains: {
                "vrc-item-bot.up.railway.app": {},
            },
        },
        volumeMounts: {
            "/app/data": legacyVrcVolume,
        },
        variables: {
            DISCORD_CLIENT_ID: preserve(),
            DISCORD_INSTALL_LINK: preserve(),
            DISCORD_TOKEN: preserve(),
            KV_PATH: preserve(),
        },
    });

    // Volume auto-backups are enabled via the Railway Dashboard to avoid CLI backupSchedules diff bugs.
    const botsData = volume("bots-data", {
        sizeMB: 1024,
        region: "asia-southeast1-eqsg3a",
    });

    const bots = service("bots", {
        source: github("liria24/liria-bots", {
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
        volumeMounts: {
            "/data": botsData,
        },
        variables: {
            RAILWAY_RUN_UID: "0",
            RAILWAY_DEPLOYMENT_DRAINING_SECONDS: "30",
            DATA_DIR: "/data",
            PUBLIC_BASE_URL: "https://discord.liria.me",
            OIDC_AUDIENCE: "https://discord.liria.me",
            VRCITEMS_MODE: "disabled",
            VOICEVOX_URL: "http://voicevox.railway.internal:50021",
            LIRIA_DISCORD_TOKEN: preserve(),
            LIRIA_OWNER_USER_IDS: preserve(),
            VRCITEMS_DISCORD_TOKEN: preserve(),
            VRCITEMS_CLIENT_ID: preserve(),
            VRCITEMS_CLIENT_SECRET: preserve(),
            TTS_DISCORD_TOKEN: preserve(),
            OAUTH_STATE_SECRET: preserve(),
            OIDC_SERVICES_JSON: preserve(),
            ALLOWED_GUILD_IDS: preserve(),
        },
    });

    const voicevox = service("voicevox", {
        source: image("voicevox/voicevox_engine:cpu-latest"),
        deploy: {
            sleepApplication: true,
            restartPolicyType: "ON_FAILURE",
            restartPolicyMaxRetries: 3,
            multiRegionConfig: {
                "asia-southeast1-eqsg3a": {
                    numReplicas: 1,
                },
            },
        },
        variables: {
            // Empty VV_HOST binds Uvicorn to both IPv4 and IPv6 on Railway private networking.
            VV_HOST: "",
            VV_PORT: "50021",
        },
    });

    return project("bots", {
        resources: [
            legacyDiscordVolume,
            legacyVrcVolume,
            legacyDiscord,
            legacyVrcItem,
            botsData,
            bots,
            voicevox,
        ],
    });
});
