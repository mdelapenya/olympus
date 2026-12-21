// Fictional village. No network, runtime database or live roster.
const village = [
  [
    'Selene',
    'Keeper of the night watch',
    'Moon terrace',
    'Brass sight',
    'Trimmed the beacon wicks',
    'The western beacon vanished. Was that cloud or smoke?',
    'Cloud. I could see the lighthouse again before the water clock emptied.',
    'Mark the safe channel with two lamps.',
    'Both lamps are burning. The fishing boats have turned for home.',
  ],
  [
    'Asteria',
    'Keeper of the shrine',
    'Laurel court',
    'Offering bowl',
    'Counted the garlands',
    'The procession reaches us at dusk. Have we enough laurel?',
    'Enough for the doorposts, if the dancers wear olive leaves.',
    'Take the spare wreaths to the fountain.',
    'The children have woven ribbons through them.',
  ],
  [
    'Urania',
    'Village scribe',
    'Hall of accounts',
    'Wax tablet',
    'Sealed the grain tally',
    'Why are there two marks beside the widow’s barley?',
    'One is her share. The other belongs to her sister across the ridge.',
    'Compare the seals before the grain is divided.',
    'The dolphin seal belongs to the sister. Both shares are set aside.',
  ],
  [
    'Orion',
    'Bronzesmith',
    'Forge by the spring',
    'Bronze tongs',
    'Quenched a hinge',
    'Can the gate be mended before the goats return?',
    'Bring me the old pin. I can hammer a new one to its length.',
    'Try the hinge with the door hanging from it.',
    'It swings at a touch. Even the smallest shepherd can open it.',
  ],
  [
    'Vega',
    'Lyre player',
    'Hillside theatre',
    'Seven-string lyre',
    'Rehearsed the chorus',
    'The last row cannot hear the flutes. Where shall we stand?',
    'By the stone steps. The wall there sends the sound uphill.',
    'Listen from the highest bench during the refrain.',
    'Every word carried. The swallows joined in at the end.',
  ],
  [
    'Damon',
    'Potter',
    'Red clay workshop',
    'Potter’s wheel',
    'Stamped the amphorae',
    'Will the oil jars be ready for the ship?',
    'The clay is dry, but a fast fire will split the handles.',
    'Check the kiln mouth and bring a test shard.',
    'The shard rang like a bell. We can unload at sunrise.',
  ],
];
const occasions = [
  [
    'The first olive pressing',
    'The miller needs the lane clear for his mule.',
    'We will take the path behind the fig trees.',
  ],
  [
    'A ship from Naxos',
    'The captain has only one tide to spare.',
    'Send a runner to the quay when the work is done.',
  ],
  [
    'The festival of the vines',
    'The dancers have filled the square.',
    'I will meet you beneath the painted portico.',
  ],
  [
    'Wind from the north',
    'The wind tore the awning from the market stalls.',
    'We can work in the lee of the granary.',
  ],
  [
    'The morning market',
    'A honey seller has taken our usual place.',
    'Leave the baskets at the fountain instead.',
  ],
  [
    'A wedding feast',
    'The bride’s brothers are waiting outside.',
    'Give them bread and figs while they wait.',
  ],
  [
    'After the rain',
    'The ford is still too deep for a donkey.',
    'Use the little stone bridge above the spring.',
  ],
  [
    'The torch race',
    'The runners will pass the shrine at sunset.',
    'Let us finish before the first torch appears.',
  ],
  [
    'The barley harvest',
    'Half the village is out in the fields.',
    'We can ask the reapers on their way home.',
  ],
  ['Visitors from the hills', 'Our guests have walked since dawn.', 'Bring them water before we begin.'],
];
const helpers = ['Myrto', 'Philon', 'Thalia', 'Kleon', 'Doris', 'Nikon', 'Melia', 'Lysias'];
export const villageLabels = {
  all: 'All',
  session: 'Gatherings',
  turn: 'Exchanges',
  tool: 'Crafts',
  subagent: 'Errands',
  git: 'Records',
};
export function createVillage(start = Date.now()) {
  const agents = village.map(([name, source, place], art) => ({
    name,
    source,
    place,
    art,
    status: 'Connected',
    at: start,
  }));
  const library = new Map(),
    events = [];
  const phases = ['session', 'turn', 'subagent', 'tool', 'subagent', 'git'];
  let seq = 0;
  function story(index, round) {
    const [name, role, place, tool, record, question, answer, task, result] = village[index];
    const [occasion, problem, solution] = occasions[round % occasions.length];
    const neighbor = village[(index + 1 + (round % 5)) % village.length][0];
    const helper = helpers[(index + round) % helpers.length];
    const title = occasion + ' · ' + place;
    const ref = round + 1;
    const message = (title, text, kind) => ({ title, text, kind, ref });
    const transcript = [
      message(neighbor, problem),
      message(name, solution),
      message(neighbor, question),
      message(name, answer),
      message(name + ' → ' + helper, task, 'subagent'),
      message(tool, record, 'tool'),
      message(helper, result),
      message(neighbor, 'I will take word to the council. Thank you, ' + name + '.'),
    ];
    const key = name + '/' + ref;
    const links = [
      { title: 'Read the exchange', kind: 'turn', ref },
      { title: 'Follow ' + helper, kind: 'subagent', ref },
    ];
    const back = [{ title: 'Full conversation', kind: 'session', ref }];
    const work = message(tool, record + ' · ' + place);
    library.set(key, {
      session: { title, rows: transcript, links },
      thread: { title, rows: transcript, links },
      turn: { title: question, rows: transcript.slice(2, 4), links: back },
      tool: { title: role, rows: [work, message(name, answer)], links: back },
      subagent: {
        title: helper + '’s errand',
        rows: [
          message(name, task),
          message(helper, result),
          message('A second messenger', 'Carry the news to ' + neighbor + '.', 'children'),
        ],
        links: back,
      },
      children: {
        title: 'At the fountain',
        rows: [
          message(helpers[(index + round + 1) % helpers.length], result),
          message(neighbor, solution),
        ],
        links: back,
      },
      git: { title: 'Village record', rows: [work, message('On the wax tablet', result)], links: back },
    });
    return [
      'Gathering · ' + occasion,
      'Spoke with ' + neighbor,
      'Sent ' + helper,
      tool + ' · ' + record,
      helper + ' returned',
      record,
    ];
  }
  function advance(at) {
    const cycle = Math.floor(seq / village.length),
      phase = cycle % phases.length,
      round = Math.floor(cycle / phases.length);
    const index = seq % village.length,
      name = village[index][0];
    const kind = story(index, round)[phase];
    events.unshift({ id: ++seq, name, at, kind, group: phases[phase], ref: round + 1 });
    if (events.length > 360) events.pop();
    if (round > 30) library.delete(name + '/' + (round - 30));
  }
  for (let i = 360; i > 0; i--) advance(start - i * 90000);
  return {
    snapshot(at = Date.now()) {
      for (const agent of agents) agent.at = at;
      return { demo: true, reader: true, period: 4000, agents, events };
    },
    advance,
    read(name, kind, ref, page) {
      if (kind === 'threads') {
        const rows = [...library]
          .filter(([key]) => key.startsWith(name + '/'))
          .reverse()
          .map(([key, v]) => ({
            title: v.session.title,
            ref: Number(key.split('/')[1]),
            kind: 'thread',
          }));
        return {
          title: 'Village chronicles',
          rows: rows.slice(page * 20, page * 20 + 20),
          more: rows.length > (page + 1) * 20,
        };
      }
      return library.get(name + '/' + ref)?.[kind];
    },
  };
}
