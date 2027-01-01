// The first field selects the island in the sprite sheet, left to right, top row first.
const village = [
  [
    0,
    'Astreo',
    'God of dusk and stars',
    'Star observatory',
    'Brass sight',
    'Charted the evening star',
    'The fishing boats are late. Which light will guide them past the reef?',
    'Look west. The first star hangs above the gap in the cliffs.',
    'Light the beacon when the star touches the ridge.',
    'Three sails just slipped through the gap.',
  ],
  [
    1,
    'Atenea',
    'Goddess of wisdom',
    'Temple of counsel',
    'Parchment scroll',
    'Drew a plan for the aqueduct',
    'Both hillsides need the spring. Which one should drink first?',
    'Neither. See where the channel forks on my scroll? Put a stone there to split the stream.',
    'Float an olive leaf down each branch.',
    'Both leaves reached the fields before the bell.',
  ],
  [
    2,
    'Hermes',
    'Messenger of the gods',
    'Hall of maps',
    'Bronze globe',
    'Traced a route to Naxos',
    'How can the olive merchant reach the ship before it sails?',
    'The market road is packed. Follow the old salt track behind the library.',
    'Take my winged sandals and mark the turn with a white stone.',
    'The merchant is aboard. How do I get these sandals to stop?',
  ],
  [
    3,
    'Hefesto',
    'God of the forge',
    'Forge by the spring',
    'Bronze tongs',
    'Quenched a hinge',
    'Can the gate be mended before the goats return?',
    'Bring me the old pin. I can hammer a new one to its length.',
    'Try the hinge with the door hanging from it.',
    'It swings at a touch. Even the smallest shepherd can open it.',
  ],
  [
    4,
    'Erato',
    'Muse of love poetry',
    'Hillside theatre',
    'Golden lyre',
    'Composed a wedding song',
    'The bride wants a song about the day they met. What rhymes with figs?',
    'Sing the first line to me. A pause can do more than a rhyme.',
    'Ask the groom to sing the last verse from the highest bench.',
    'He forgot the words, but she sang them back to him.',
  ],
  [
    5,
    'Zeus',
    'God of thunder',
    'Throne of Olympus',
    'Thunderbolt',
    'Called rain over the ridge',
    'The cistern is empty. Can you spare a cloud for the village?',
    'One small cloud. The threshing floor must stay dry until the grain is in.',
    'Ring the bronze bell when the last sack is indoors.',
    'The bell rang, the sky cracked, and now the cistern is singing.',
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
  const agents = village.map(([art, name, source, place]) => ({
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
    const [, name, role, place, tool, record, question, answer, task, result] = village[index];
    const [occasion, problem, solution] = occasions[round % occasions.length];
    const neighbor = agents[(index + 1 + (round % (agents.length - 1))) % agents.length].name;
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
      name = agents[index].name;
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

// A self-contained walkthrough. No event here is a command or a live receipt.
export const reviewStory = [
  ['Assign', 'Slack links the work', 'Hermes asks Atenea to review Hefesto’s gate repair. Olympus checks her grant and keeps PR #42 linked to the thread for issue #17.', 'waiting', 0],
  ['Review', 'Atenea checks the first revision', 'The assignment reserves one attempt for this revision. Atenea finds that the hinge sticks under load and requests a change.', 'running', 1],
  ['Update', 'GitHub reports a new commit', 'Hefesto moves the hinge. Olympus matches the new head to the existing review and queues a follow-up without another Slack ping.', 'waiting', 1],
  ['Recover', 'The connection drops', 'The second launch may have started. Olympus holds the assignment while it checks the saved execution record. A timeout alone cannot authorize a duplicate worker.', 'blocked', 2],
  ['Re-review', 'The same review resumes', 'The checkpoint confirms the launch. Atenea tests the new hinge in the original session. The attempt count stays at two.', 'running', 2],
  ['Verify', 'GitHub confirms the review', 'Atenea approves the corrected revision. Olympus checks the review against the current head and records the acknowledgement.', 'finished', 2],
  ['Retire', 'The gate is ready', 'The team merges PR #42. Olympus retires the assignment and keeps its receipts so a delayed notification cannot reopen it.', 'retired', 2],
];

export function reviewFrame(index, now = Date.now()) {
  const [, , , phase, attempts] = reviewStory[index];
  const pending = index === 0;
  const queued = index === 2 || index === 3;
  const observed = index < 2 ? 1 : 2;
  return {
    at: new Date(now).toISOString(),
    degraded: phase === 'blocked',
    reconciliation: {
      Mode: 'active', Available: true, Epoch: 1, Observed: observed,
      Pending: Number(pending), Queued: Number(queued), Delivered: observed - pending - queued,
      Rejected: 0, WorkAcks: Number(index >= 5), Assignments: 1,
      Completed: Number(index >= 5), Retired: Number(index === 6),
    },
    work: [{
      owner: 'Atenea', role: 'reviewer', stage: 'implementation', issue: 17, pr: 42,
      head: index < 2 ? 'ac01473c19' : 'be2765a813', phase, attempts,
    }],
  };
}
